package controller

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/watchdog"
	"github.com/unitaryai/osmia/internal/webhook"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
	"github.com/unitaryai/osmia/pkg/plugin/scm"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

func TestMergeReleaseTrainKeepsNewest(t *testing.T) {
	f := newReleaseFixture(t)
	f.resultLog = `{"type":"result","success":true,"summary":"released"}`
	store := f.openStore()
	r, poller, _, _ := f.start(store)
	first := f.watchTrainOrigin(r, poller, 42, 12, "main")
	// The lower MR numbers merge later. Tied merge times use MR number.
	older := f.watchTrainOrigin(r, poller, 40, 12, "main")
	newest := f.watchTrainOrigin(r, poller, 41, 12, "main")
	f.mergeTrainRequest(poller, &first, releaseAttemptFinish)
	active := f.waitForTrainJob(store, first, taskrun.StateRunning)
	f.mergeTrainRequest(poller, &older, releaseAttemptFinish.Add(time.Minute))
	f.mergeTrainRequest(poller, &newest, older.MergedAt)
	assert.Equal(t, 1, f.releaseCreateCount())
	f.assertTrainComment(older, newest, "ships in the release")

	completeReleaseTestJob(t, f.kube, active, "release-pod", releaseAttemptFinish)
	job := f.waitForTrainJob(store, newest, taskrun.StateRunning)
	var runsNewestSHA bool
	for _, variable := range job.Spec.Template.Spec.Containers[0].Env {
		if variable.Name == command.MergeSHAEnv && variable.Value == newest.MergeSHA {
			runsNewestSHA = true
		}
	}
	assert.True(t, runsNewestSHA, "release command receives the newest merge SHA")
	poller.Poll(f.ctx)
	assert.Equal(t, 2, f.releaseCreateCount())
}

func TestMergeReleaseTrainStartsWithNewestInOnePoll(t *testing.T) {
	f := newReleaseFixture(t)
	store := f.openStore()
	r, poller, _, _ := f.start(store)
	older := f.watchTrainOrigin(r, poller, 43, 12, "main")
	newer := f.watchTrainOrigin(r, poller, 42, 12, "main")
	f.setTrainMerge(&older, releaseAttemptFinish)
	f.setTrainMerge(&newer, releaseAttemptFinish.Add(time.Minute))

	poller.Poll(f.ctx)

	f.waitForTrainJob(store, newer, taskrun.StateRunning)
	f.assertTrainComment(older, newer, "already contains")
	assert.Equal(t, 1, f.releaseCreateCount())
}

func TestMergeReleaseTrainWaitsThroughExpiredClaimLookupTimeout(t *testing.T) {
	f := newReleaseFixture(t)
	store := f.openStore()
	r, poller, _, stop := f.start(store)
	first := f.watchTrainOrigin(r, poller, 42, 12, "main")
	queued := f.watchTrainOrigin(r, poller, 43, 12, "main")
	stop()
	kube := f.kube.Interface.(*fake.Clientset)
	var lostResponse, lostLookup atomic.Bool
	kube.PrependReactor("create", "jobs", func(action ktesting.Action) (bool, runtime.Object, error) {
		job := action.(ktesting.CreateAction).GetObject().(*batchv1.Job)
		if !strings.HasPrefix(job.Name, "osmia-release-") || !lostResponse.CompareAndSwap(false, true) {
			return false, nil, nil
		}
		if err := kube.Tracker().Create(action.GetResource(), job, action.GetNamespace()); err != nil {
			return true, nil, err
		}
		return true, nil, context.DeadlineExceeded
	})
	f.mergeTrainRequest(poller, &first, releaseAttemptFinish)
	active := f.waitForTrainJob(store, first, taskrun.StateLaunching)
	f.mergeTrainRequest(poller, &queued, releaseAttemptFinish.Add(time.Minute))
	require.Equal(t, 1, f.releaseCreateCount())
	f.clock.Step(10 * time.Minute)
	kube.PrependReactor("get", "jobs", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.(ktesting.GetAction).GetName() == active.Name && lostLookup.CompareAndSwap(false, true) {
			return true, nil, context.DeadlineExceeded
		}
		return false, nil, nil
	})

	store = f.openStore()
	_, _, _, _ = f.start(store)
	f.waitForTrainJob(store, first, taskrun.StateRunning)
	assert.True(t, lostLookup.Load())
	assert.Equal(t, 1, f.releaseCreateCount())
}

func TestMergeReleaseTrainWaitsForJobDespiteWatchdog(t *testing.T) {
	f := newReleaseFixture(t)
	store := f.openStore()
	r, poller, _, stop := f.start(store)
	first := f.watchTrainOrigin(r, poller, 42, 12, "main")
	queued := f.watchTrainOrigin(r, poller, 43, 12, "main")
	f.mergeTrainRequest(poller, &first, releaseAttemptFinish)
	active := f.waitForTrainJob(store, first, taskrun.StateRunning)
	f.mergeTrainRequest(poller, &queued, releaseAttemptFinish.Add(time.Minute))
	stop()

	id := active.Labels[jobbuilder.LabelTaskRunID]
	_, err := store.UpdateIfState(f.ctx, id, taskrun.StateRunning, func(run *taskrun.TaskRun) (bool, error) {
		run.CostUSD = 2
		return true, nil
	})
	require.NoError(t, err)
	_, err = f.kube.CoreV1().Pods(active.Namespace).Create(f.ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "release-pod", Labels: map[string]string{batchv1.JobNameLabel: active.Name}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: "agent", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	cfg := watchdog.Config{CheckIntervalSeconds: 1, MinConsecutiveTicks: 1}
	cfg.Rules.MaxCostPerJob = 1
	f.start(f.openStore(), WithWatchdog(watchdog.New(cfg, f.logger)))

	require.Never(t, func() bool {
		run, err := store.Get(f.ctx, id)
		return err == nil && run.State != taskrun.StateRunning
	}, 2*time.Second, 50*time.Millisecond)
	assert.Equal(t, 1, f.releaseCreateCount())
}

func TestMergeReleaseTrainIsolatesDestinations(t *testing.T) {
	for _, target := range []struct {
		name    string
		project int64
		branch  string
	}{
		{name: "project", project: 13, branch: "main"},
		{name: "branch", project: 12, branch: "stable"},
	} {
		t.Run(target.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			store := f.openStore()
			r, poller, _, stop := f.start(store)
			first := f.watchTrainOrigin(r, poller, 42, 12, "main")
			f.mergeTrainRequest(poller, &first, releaseAttemptFinish)
			f.waitForTrainJob(store, first, taskrun.StateRunning)
			if target.branch != "main" {
				stop()
				cfg := *f.cfg
				cfg.MergeRelease.TargetBranch = target.branch
				f.cfg = &cfg
				r, poller, _, _ = f.start(store)
			}
			other := f.watchTrainOrigin(r, poller, 43, target.project, target.branch)
			f.mergeTrainRequest(poller, &other, releaseAttemptFinish.Add(time.Minute))
			f.waitForTrainJob(store, other, taskrun.StateRunning)
			assert.Equal(t, 2, f.releaseCreateCount())
		})
	}
}

func TestMergeReleaseTrainAdvancesAfterRestart(t *testing.T) {
	for _, outcome := range []struct {
		state        taskrun.State
		log, summary string
	}{
		{taskrun.StateSucceeded, `{"type":"result","success":true,"summary":"released"}`, "released"},
		{taskrun.StateFailed, `{"type":"result","success":false,"summary":"release failed"}`, "release failed"},
	} {
		t.Run(string(outcome.state), func(t *testing.T) {
			f := newReleaseFixture(t)
			f.resultLog = outcome.log
			store := f.openStore()
			r, poller, _, stop := f.start(store)
			first := f.watchTrainOrigin(r, poller, 42, 12, "main")
			queued := f.watchTrainOrigin(r, poller, 43, 12, "main")
			f.mergeTrainRequest(poller, &first, releaseAttemptFinish)
			active := f.waitForTrainJob(store, first, taskrun.StateRunning)
			f.mergeTrainRequest(poller, &queued, releaseAttemptFinish.Add(time.Minute))
			require.Equal(t, 1, f.releaseCreateCount())
			stop()

			// Recovery must use the stored merge when SCM is unavailable.
			f.scm.mu.Lock()
			f.scm.err = context.DeadlineExceeded
			f.scm.mu.Unlock()
			store = f.openStore()
			_, _, tickets, stop := f.start(store)
			require.Equal(t, 1, f.releaseCreateCount())
			completeReleaseTestJob(t, f.kube, active, "release-pod", releaseAttemptFinish)
			id := active.Labels[jobbuilder.LabelTaskRunID]
			f.waitForRun(store, id, outcome.state)
			f.waitForComment(store, id, 1, false)
			f.waitForTrainJob(store, queued, taskrun.StateRunning)
			stop()
			assert.Equal(t, 2, f.releaseCreateCount())
			require.Len(t, tickets.comments["T-42"], 1)
			assert.Contains(t, tickets.comments["T-42"][0], outcome.summary)
		})
	}
}

func TestMergeReleaseTrainClosesLateOlderMerge(t *testing.T) {
	f := newReleaseFixture(t)
	f.resultLog = `{"type":"result","success":true,"summary":"released"}`
	store := f.openStore()
	r, poller, _, stop := f.start(store)
	newer := f.watchTrainOrigin(r, poller, 42, 12, "main")
	older := f.watchTrainOrigin(r, poller, 43, 12, "main")
	f.mergeTrainRequest(poller, &newer, releaseAttemptFinish.Add(time.Minute))
	active := f.waitForTrainJob(store, newer, taskrun.StateRunning)
	completeReleaseTestJob(t, f.kube, active, "release-pod", releaseAttemptFinish)
	f.waitForRun(store, active.Labels[jobbuilder.LabelTaskRunID], taskrun.StateSucceeded)
	stop()
	_, poller, _, _ = f.start(f.openStore())

	f.mergeTrainRequest(poller, &older, releaseAttemptFinish)
	f.assertTrainComment(older, newer, "already contains")
	assert.False(t, poller.IsTracked(older.URL))
	assert.Equal(t, 1, f.releaseCreateCount())
}

func (f *releaseFixture) watchTrainOrigin(r *Reconciler, poller *reviewpoller.Poller, number int, project int64, target string) scm.PullRequest {
	f.t.Helper()
	ticketID := fmt.Sprintf("T-%d", number)
	request := openReleaseRequest()
	request.Number, request.ProjectID, request.SourceProjectID = number, project, project
	request.URL = fmt.Sprintf("%s/-/merge_requests/%d", releaseRepo, number)
	request.BranchName, request.BaseBranch = "osmia/"+ticketID, target
	f.scm.setRequest(request)
	require.NoError(f.t, r.ProcessTicket(f.ctx, ticketing.Ticket{ID: ticketID, RepoURL: releaseRepo}))
	run, ok := r.GetTaskRun(ticketID + "-1")
	require.True(f.t, ok)
	id, name := run.ID, run.JobName
	f.originLogs.Store("pod-"+id, releaseOriginLog(request.BranchName, request.URL))
	job, err := f.jobs().Get(f.ctx, name, metav1.GetOptions{})
	require.NoError(f.t, err)
	completeReleaseTestJob(f.t, f.kube, *job, "pod-"+id, releaseAttemptFinish)
	require.Eventually(f.t, func() bool { return poller.IsTracked(request.URL) }, 5*time.Second, 5*time.Millisecond)
	return request
}

func (f *releaseFixture) mergeTrainRequest(poller *reviewpoller.Poller, request *scm.PullRequest, mergedAt time.Time) {
	f.setTrainMerge(request, mergedAt)
	poller.Poll(f.ctx)
}

func (f *releaseFixture) setTrainMerge(request *scm.PullRequest, mergedAt time.Time) {
	request.State, request.MergeSHA, request.MergedAt = "merged", fmt.Sprintf("%040x", request.Number), mergedAt
	f.scm.setRequest(*request)
}

func (f *releaseFixture) waitForTrainJob(store taskrun.TaskRunStore, request scm.PullRequest, state taskrun.State) batchv1.Job {
	f.t.Helper()
	var job *batchv1.Job
	require.Eventually(f.t, func() bool {
		runs, err := store.ListByTicketID(f.ctx, fmt.Sprintf("T-%d", request.Number))
		if err != nil {
			return false
		}
		for _, run := range runs {
			if run.MergeRelease != nil && run.MergeRelease.SHA == request.MergeSHA && run.State == state {
				job, err = f.jobs().Get(f.ctx, run.JobName, metav1.GetOptions{})
				return err == nil
			}
		}
		return false
	}, 5*time.Second, 5*time.Millisecond, "release for MR !%d did not reach %s", request.Number, state)
	return *job
}

func (f *releaseFixture) assertTrainComment(older, newer scm.PullRequest, message string) {
	f.t.Helper()
	require.Eventually(f.t, func() bool {
		f.scm.mu.Lock()
		defer f.scm.mu.Unlock()
		comments := f.scm.comments[older.URL]
		return len(comments) == 1 && strings.Contains(comments[0], newer.MergeSHA) &&
			strings.Contains(comments[0], newer.URL) && strings.Contains(comments[0], message)
	}, 5*time.Second, 5*time.Millisecond)
}

func saveObservedReleaseOrigin(t *testing.T, store taskrun.TaskRunStore) *taskrun.TaskRun {
	t.Helper()
	origin := succeeded("origin", releaseRequest, releaseAttemptFinish)
	origin.RepoURL = releaseRepo
	origin.VerifiedMergeRequest = &taskrun.VerifiedMergeRequest{
		URL: releaseRequest, Backend: "gitlab", Instance: "https://scm.example/api/v4",
		ProjectID: 12, Number: 42, TargetBranch: "main",
	}
	origin.MergeReleaseWatch = taskrun.MergeReleasePending
	origin.ObservedMerge = &taskrun.ObservedMerge{SHA: releaseSHA, MergedAt: releaseAttemptFinish}
	require.NoError(t, store.Save(t.Context(), origin))
	return origin
}

type pausedWebhookEngine struct {
	mockEngine
	entered, proceed chan struct{}
}

func (e *pausedWebhookEngine) BuildExecutionSpec(task engine.Task, cfg engine.EngineConfig) (*engine.ExecutionSpec, error) {
	close(e.entered)
	<-e.proceed
	return e.mockEngine.BuildExecutionSpec(task, cfg)
}

func TestReleaseCannotClaimSlotDuringWebhookAdmission(t *testing.T) {
	for _, kind := range []string{"incident", "review"} {
		t.Run(kind, func(t *testing.T) {
			f := newReleaseFixture(t)
			f.cfg.GuardRails.MaxConcurrentJobs = 1
			f.cfg.ReviewTasks = reviewTestConfig().ReviewTasks
			f.cfg.Callbacks = reviewTestConfig().Callbacks
			store := f.openStore()
			origin := saveObservedReleaseOrigin(t, store)
			eng := &pausedWebhookEngine{mockEngine: mockEngine{name: "claude-code"}, entered: make(chan struct{}), proceed: make(chan struct{})}
			r := NewReconciler(f.cfg, testLogger(), WithTaskRunStore(store), WithK8sClient(f.kube),
				WithNamespace(releaseNamespace), WithJobBuilder(jobbuilder.NewJobBuilder(releaseNamespace)), WithEngine(eng))
			r.jobsRecovered.Store(true)

			admitted := make(chan error, 1)
			go func() {
				if kind == "incident" {
					admitted <- r.AdmitIncidentEvent(t.Context(), incidentTestEvent("01HZRACE"))
					return
				}
				_, err := r.SubmitReviewTask(t.Context(), webhook.ReviewTaskRequest{
					RequestID: "review", Engine: "claude-code", RepoURL: releaseRepo,
					CheckoutRef: "main", Prompt: "Review the change", CallbackURL: "http://127.0.0.1/callback",
				})
				admitted <- err
			}()
			select {
			case <-eng.entered:
			case err := <-admitted:
				t.Fatalf("webhook returned before building: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("webhook did not reach the engine")
			}
			err := r.reconcileMergeReleaseTrain(t.Context(), origin.VerifiedMergeRequest.Destination())
			close(eng.proceed)
			require.NoError(t, <-admitted)
			require.NoError(t, err)

			runs, err := store.List(t.Context())
			require.NoError(t, err)
			require.Len(t, runs, 2, "only the origin and the admitted webhook should exist")
			jobs, err := f.jobs().List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			assert.Len(t, jobs.Items, 1)
		})
	}
}

func TestReleaseFromLegacyOriginWaitsForUseCase(t *testing.T) {
	f := newReleaseFixture(t)
	f.cfg.Concurrency.KeyFrom = &config.ConcurrencyKeySource{CustomField: "Use Case"}
	store := f.openStore()
	origin := saveObservedReleaseOrigin(t, store)
	active := runningRun("active", "active", "running-job", time.Now())
	active.ConcurrencyKey = "shared"
	require.NoError(t, store.Save(t.Context(), active))
	r := NewReconciler(f.cfg, testLogger(), WithTaskRunStore(store), WithK8sClient(f.kube),
		WithNamespace(releaseNamespace), WithJobBuilder(jobbuilder.NewJobBuilder(releaseNamespace)),
		WithTicketing(fetchingShortcut{newMockTicketing(nil), "shared"}))
	destination := origin.VerifiedMergeRequest.Destination()

	require.NoError(t, r.reconcileMergeReleaseTrain(t.Context(), destination))
	assert.Zero(t, f.releaseCreateCount())

	active.State = taskrun.StateSucceeded
	require.NoError(t, store.Save(t.Context(), active))
	require.NoError(t, r.reconcileMergeReleaseTrain(t.Context(), destination))
	runs, err := store.ListByTicketID(t.Context(), origin.TicketID)
	require.NoError(t, err)
	require.Len(t, runs, 2)
	for _, run := range runs {
		if run.MergeRelease != nil {
			assert.Equal(t, "shared", run.ConcurrencyKey)
		}
	}
	assert.Equal(t, 1, f.releaseCreateCount())
}

func TestMergeReleaseTrainAdvancesWhenLegacyStoryIsDeleted(t *testing.T) {
	ctx := t.Context()
	f := newReleaseFixture(t)
	f.cfg.Concurrency.KeyFrom = &config.ConcurrencyKeySource{CustomField: "Use Case"}
	store := f.openStore()
	newest := saveObservedReleaseOrigin(t, store)
	older := *newest
	older.ID, older.IdempotencyKey, older.TicketID = "older", "older", "41"
	older.ConcurrencyKey = "shared"
	older.ObservedMerge = &taskrun.ObservedMerge{SHA: "older-sha", MergedAt: releaseAttemptFinish.Add(-time.Minute)}
	require.NoError(t, store.Save(ctx, &older))
	status := http.StatusServiceUnavailable
	backend := recoveryKeyLookup{newMockTicketing(nil), func(context.Context) error {
		return ticketing.HTTPStatusError(status)
	}}
	r := NewReconciler(f.cfg, testLogger(), WithTaskRunStore(store), WithK8sClient(f.kube),
		WithNamespace(releaseNamespace), WithJobBuilder(jobbuilder.NewJobBuilder(releaseNamespace)), WithTicketing(backend))
	destination := newest.VerifiedMergeRequest.Destination()

	require.ErrorIs(t, r.reconcileMergeReleaseTrain(ctx, destination), ticketing.HTTPStatusError(status))
	assert.Zero(t, f.releaseCreateCount())
	saved, err := store.Get(ctx, newest.ID)
	require.NoError(t, err)
	require.Equal(t, taskrun.MergeReleasePending, saved.MergeReleaseWatch)

	status = http.StatusNotFound
	require.NoError(t, r.reconcileMergeReleaseTrain(ctx, destination))
	saved, err = store.Get(ctx, newest.ID)
	require.NoError(t, err)
	assert.Equal(t, taskrun.MergeReleaseClosed, saved.MergeReleaseWatch)
	runs, err := store.ListByTicketID(ctx, older.TicketID)
	require.NoError(t, err)
	require.Len(t, runs, 2)
	assert.Equal(t, 1, f.releaseCreateCount())
}
