package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	batchclient "k8s.io/client-go/kubernetes/typed/batch/v1"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	"github.com/unitaryai/osmia/internal/callback"
	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/metrics"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/tournament"
	"github.com/unitaryai/osmia/internal/usecase"
	"github.com/unitaryai/osmia/internal/webhook"
	"github.com/unitaryai/osmia/pkg/plugin/notifications/slack"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing/shortcut"
)

const recoveryNamespace = "osmia"

func runningRun(id, key, job string, updated time.Time) *taskrun.TaskRun {
	return &taskrun.TaskRun{
		ID:                id,
		IdempotencyKey:    key,
		TicketID:          "ticket-" + key,
		TicketTitle:       "Title of " + key,
		TicketDescription: "Description of " + key,
		RepoURL:           "https://github.com/acme/widgets",
		State:             taskrun.StateRunning,
		JobName:           job,
		CreatedAt:         updated.Add(-time.Minute),
		UpdatedAt:         updated,
	}
}

func agentJob(name string) *batchv1.Job {
	return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: recoveryNamespace}}
}

func TestRunningTaskRunsToRestore(t *testing.T) {
	now := time.Now()
	older := runningRun("tr-old", "k1", "job-old", now.Add(-time.Hour))
	newer := runningRun("tr-new", "k1", "job-new", now)
	succeeded := runningRun("tr-done", "k2", "job-done", now)
	succeeded.State = taskrun.StateSucceeded
	noJob := runningRun("tr-nojob", "k3", "", now)
	other := runningRun("tr-other", "k4", "job-other", now.Add(-2*time.Hour))
	finishedLater := runningRun("tr-finished", "k1", "job-finished", now)
	finishedLater.State = taskrun.StateSucceeded

	tests := []struct {
		name string
		runs []*taskrun.TaskRun
		want []string
	}{
		{name: "nothing persisted", runs: nil, want: []string{}},
		{name: "running runs without Jobs still need settling", runs: []*taskrun.TaskRun{succeeded, noJob, other}, want: []string{"tr-other", "tr-nojob"}},
		{name: "the newest run per key wins", runs: []*taskrun.TaskRun{newer, older}, want: []string{"tr-new"}},
		{name: "oldest first", runs: []*taskrun.TaskRun{newer, other}, want: []string{"tr-other", "tr-new"}},
		{name: "a newer finished run beats an older running one", runs: []*taskrun.TaskRun{older, finishedLater}, want: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := runningTaskRunsToRestore(tt.runs)
			ids := make([]string, 0, len(got))
			for _, tr := range got {
				ids = append(ids, tr.ID)
			}
			assert.Equal(t, tt.want, ids)
		})
	}
}

// TestRestoreRunningJobs_SurvivesRestart covers the motivating case: the
// controller is replaced while an agent Job runs, and the new process must
// track that Job again, count it against the concurrency limit, and have the
// ticket details completion handling needs.
func TestRestoreRunningJobs_SurvivesRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "runs.db")
	store, err := taskrun.NewSQLiteStore(ctx, path, testLogger())
	require.NoError(t, err)
	live := runningRun("tr-live", "k-live", "job-live", time.Now())
	live.TicketURL = "https://example.org/tickets/k-live"
	live.State = taskrun.StateQueued
	live.ConcurrencyKey = "shared"
	claimed, err := store.Claim(ctx, live, 5)
	require.NoError(t, err)
	require.True(t, claimed)
	require.NoError(t, store.Close())

	store, err = taskrun.NewSQLiteStore(ctx, path, testLogger())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	client := fake.NewSimpleClientset(agentJob("job-live"))
	r := NewReconciler(&config.Config{}, testLogger(), WithTaskRunStore(store),
		WithK8sClient(client), WithNamespace(recoveryNamespace))

	require.True(t, r.restoreRunningJobs(ctx))

	got, ok := r.GetTaskRun("k-live")
	require.True(t, ok)
	assert.Equal(t, "tr-live", got.ID)
	assert.Equal(t, taskrun.StateRunning, got.State)
	assert.Equal(t, 1, r.activeJobCount())
	assert.Equal(t, ticketing.Ticket{
		ID:          "ticket-k-live",
		Title:       "Title of k-live",
		Description: "Description of k-live",
		RepoURL:     "https://github.com/acme/widgets",
		ExternalURL: live.TicketURL,
	}, r.ticketCache["ticket-k-live"])
	assert.Equal(t, live.TicketURL, r.taskForRun(got).TicketURL)
	assert.Equal(t, live.RepoURL, r.ticketCache[live.TicketID].RepoURL)
	var lookups int
	for _, action := range client.Actions() {
		if action.Matches("get", "jobs") {
			lookups++
		}
	}
	assert.Equal(t, 1, lookups)

	waiting := taskrun.New("tr-waiting", "k-waiting", "different-story", "codex")
	waiting.ConcurrencyKey = "shared"
	claimed, err = store.Claim(ctx, waiting, 5)
	require.NoError(t, err)
	assert.False(t, claimed)
}

func TestRestoreRunningJobs_FailsRetryWhenReplacementJobIsMissing(t *testing.T) {
	ctx := context.Background()
	store := taskrun.NewMemoryStore()
	tr := runningRun("tr-1", "k1", "job-1", time.Now())
	tr.State = taskrun.StateRetrying
	tr.PendingJobName = "job-1-r1"
	tr.RetryCount = 1
	tr.MaxRetries = 2
	require.NoError(t, store.Save(ctx, tr))

	backend := newMockTicketing(nil)
	r := NewReconciler(testConfig(), testLogger(),
		WithTaskRunStore(store),
		WithK8sClient(fake.NewSimpleClientset(agentJob(tr.JobName))),
		WithNamespace(recoveryNamespace),
		WithTicketing(backend),
	)

	require.True(t, r.restoreRunningJobs(ctx))

	stored, err := store.Get(ctx, tr.ID)
	require.NoError(t, err)
	require.Equal(t, taskrun.StateFailed, stored.State)
	assert.True(t, stored.IsTerminal())
	assert.Empty(t, stored.PendingJobName)
	assert.Equal(t, []string{tr.TicketID}, backend.markedFailed)
}

func TestRestoreRunningJobs_ReprocessesFailedJobWhenRetryHasNoPendingJob(t *testing.T) {
	ctx := context.Background()
	store := taskrun.NewMemoryStore()
	tr := runningRun("tr-1", "k1", "job-1", time.Now())
	tr.State = taskrun.StateRetrying
	require.NoError(t, store.Save(ctx, tr))

	job := agentJob(tr.JobName)
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	backend := newMockTicketing(nil)
	r := NewReconciler(testConfig(), testLogger(),
		WithTaskRunStore(store),
		WithK8sClient(fake.NewSimpleClientset(job)),
		WithNamespace(recoveryNamespace),
		WithTicketing(backend),
	)

	require.True(t, r.restoreRunningJobs(ctx))
	r.checkRunningJobs(ctx)

	stored, err := store.Get(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, taskrun.StateFailed, stored.State)
	assert.Equal(t, []string{tr.TicketID}, backend.markedFailed)
}

func TestRunSettlesRetryingRunAfterRestart(t *testing.T) {
	for _, tt := range []struct {
		name       string
		pendingJob string
	}{
		{name: "replacement missing", pendingJob: "job-1-r1"},
		{name: "no replacement recorded"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := taskrun.NewMemoryStore()
			tr := runningRun("tr-1", "k1", "job-1", time.Now())
			tr.State = taskrun.StateRetrying
			tr.PendingJobName = tt.pendingJob
			tr.MaxRetries = 2

			job := agentJob(tr.JobName)
			if tt.pendingJob == "" {
				job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
				tr.RetryCount = tr.MaxRetries
			}
			require.NoError(t, store.Save(ctx, tr))
			backend := newMockTicketing(nil)
			r := NewReconciler(testConfig(), testLogger(),
				WithTaskRunStore(store),
				WithK8sClient(fake.NewSimpleClientset(job)),
				WithNamespace(recoveryNamespace),
				WithTicketing(backend),
			)
			runThroughRecovery(t, r)

			stored, err := store.Get(ctx, tr.ID)
			require.NoError(t, err)
			assert.Equal(t, taskrun.StateFailed, stored.State)
			assert.True(t, stored.IsTerminal())
			assert.Equal(t, []string{tr.TicketID}, backend.markedFailed)
		})
	}
}

func runThroughRecovery(t *testing.T, r *Reconciler) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r.ticketing = &stopAfterRecoveryPoll{Backend: r.ticketing, cancel: cancel}
	require.ErrorIs(t, r.Run(ctx, time.Millisecond), context.Canceled)
}

type stopAfterRecoveryPoll struct {
	ticketing.Backend
	cancel context.CancelFunc
	polled bool
}

func (b *stopAfterRecoveryPoll) PollReadyTickets(ctx context.Context) ([]ticketing.Ticket, error) {
	if b.polled {
		b.cancel()
	}
	b.polled = true
	return b.Backend.PollReadyTickets(ctx)
}

func TestAdoptRunningJobs(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name        string
		run         *taskrun.TaskRun
		jobs        []*batchv1.Job
		preTracked  bool
		wantTracked bool
		want        jobRecoveryCounts
	}{
		{
			name:        "a run whose job still exists is restored",
			run:         runningRun("tr-1", "k1", "job-1", now),
			jobs:        []*batchv1.Job{agentJob("job-1")},
			wantTracked: true,
			want:        jobRecoveryCounts{restored: 1},
		},
		{
			name: "a run whose job is gone is left alone",
			run:  runningRun("tr-1", "k1", "job-1", now),
			want: jobRecoveryCounts{jobGone: 1},
		},
		{
			name: "a tournament run is skipped",
			run: func() *taskrun.TaskRun {
				tr := runningRun("tr-1", "k1", "job-1", now)
				tr.TournamentID = "tournament-1"
				return tr
			}(),
			jobs: []*batchv1.Job{agentJob("job-1")},
			want: jobRecoveryCounts{tournament: 1},
		},
		{
			name:        "a key this process already tracks is not replaced",
			run:         runningRun("tr-1", "k1", "job-1", now),
			jobs:        []*batchv1.Job{agentJob("job-1")},
			preTracked:  true,
			wantTracked: true,
			want:        jobRecoveryCounts{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			for _, j := range tt.jobs {
				_, err := client.BatchV1().Jobs(recoveryNamespace).Create(context.Background(), j, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			r := NewReconciler(&config.Config{}, testLogger(),
				WithK8sClient(client),
				WithNamespace(recoveryNamespace),
			)
			current := &taskrun.TaskRun{ID: "tr-current", IdempotencyKey: "k1", State: taskrun.StateRunning}
			if tt.preTracked {
				r.taskRuns["k1"] = current
			}

			got := r.adoptRunningJobs(context.Background(), []*taskrun.TaskRun{tt.run}, nil)

			assert.Equal(t, tt.want, got)
			tracked, ok := r.GetTaskRun("k1")
			assert.Equal(t, tt.wantTracked, ok)
			if tt.preTracked {
				assert.Same(t, current, tracked, "the run this process started must be kept")
			}
		})
	}
}

// TestAdoptTaskRun_RestoresEngineChain checks that a re-adopted run can still
// fall back to the next engine if its Job fails.
func TestAdoptTaskRun_RestoresEngineChain(t *testing.T) {
	r := NewReconciler(&config.Config{}, testLogger())
	tr := runningRun("tr-1", "k1", "job-1", time.Now())
	tr.EngineChain = []string{"claude-code", "codex"}

	require.True(t, r.adoptTaskRun(tr))

	assert.Equal(t, []string{"claude-code", "codex"}, r.engineChains["k1"])
}

// TestRestoreRunningJobs_RetriesAfterLookupFailure checks that a passing API
// error does not leave a live Job unwatched until the next restart: recovery
// reports itself incomplete, and the next pass adopts the run.
func TestRestoreRunningJobs_RetriesAfterLookupFailure(t *testing.T) {
	ctx := context.Background()
	store := taskrun.NewMemoryStore()
	require.NoError(t, store.Save(ctx, runningRun("tr-1", "k1", "job-1", time.Now())))

	client := fake.NewSimpleClientset(agentJob("job-1"))
	failures := 1
	client.PrependReactor("get", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failures == 0 {
			return false, nil, nil
		}
		failures--
		return true, nil, errors.New("api server unavailable")
	})
	r := NewReconciler(&config.Config{}, testLogger(),
		WithTaskRunStore(store),
		WithK8sClient(client),
		WithNamespace(recoveryNamespace),
	)

	assert.False(t, r.restoreRunningJobs(ctx), "a failed lookup leaves recovery incomplete")
	_, tracked := r.GetTaskRun("k1")
	assert.False(t, tracked)

	assert.True(t, r.restoreRunningJobs(ctx))
	_, tracked = r.GetTaskRun("k1")
	assert.True(t, tracked)
}

// TestResolvePodName_UsesJobName checks the stream reader finds the pod of
// the run's current Job. Continuation, retry and fallback Jobs carry a
// suffixed TaskRun ID label, so a lookup by TaskRun ID found the first
// attempt's pod instead.
func TestResolvePodName_UsesJobName(t *testing.T) {
	pod := func(name, job string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: recoveryNamespace,
				Labels:    map[string]string{batchv1.JobNameLabel: job},
			},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "agent",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
			}}},
		}
	}
	client := fake.NewSimpleClientset(
		pod("first-attempt", "osmia-tr-1"),
		pod("fallback-attempt", "osmia-tr-1-fb2"),
	)
	r := NewReconciler(&config.Config{}, testLogger(), WithK8sClient(client), WithNamespace(recoveryNamespace))

	got, err := r.resolveAgentPod(context.Background(), "osmia-tr-1-fb2")

	require.NoError(t, err)
	assert.Equal(t, "fallback-attempt", got.Name)
}

// TestLaunchFallbackJob_PersistsNewJob checks the fallback launch is saved,
// so a restart finds the fallback Job rather than a Retrying run pointing at
// the previous engine's Job.
func TestLaunchFallbackJob_PersistsNewJob(t *testing.T) {
	tr := runningTaskRun()
	tr.JobName = "job-tr-1"
	r, _ := diagnosisReconciler(tr, []string{"claude-code", "codex"}, false)
	r.taskRunStore = taskrun.NewMemoryStore()
	r.jobBuilder = &mockJobBuilder{}
	r.k8sClient = fake.NewSimpleClientset()
	r.namespace = "test-ns"

	r.handleJobFailed(context.Background(), tr, "tests did not pass")

	stored, err := r.taskRunStore.Get(context.Background(), tr.ID)
	require.NoError(t, err)
	assert.Equal(t, taskrun.StateRunning, stored.State)
	assert.Equal(t, "job-tr-1-fb2", stored.JobName)
}

// TestTournamentRunsAreNotReadopted launches a real tournament, candidates
// and judge, then restarts with every Job still present. Tournament progress
// is held in memory, so none of those runs may be adopted as an ordinary
// task: completing a candidate that way would close the ticket with no
// winner chosen.
func TestTournamentRunsAreNotReadopted(t *testing.T) {
	ctx := context.Background()
	store := taskrun.NewMemoryStore()
	k8s := fake.NewSimpleClientset()
	cfg := testConfig()
	cfg.CompetitiveExecution = config.CompetitiveExecutionConfig{Enabled: true, DefaultCandidates: 2}
	coordinator := tournament.NewCoordinator(testLogger())
	judge := &capturingEngine{mockEngine: mockEngine{name: "claude-code"}}
	r := NewReconciler(cfg, testLogger(),
		WithEngine(judge),
		WithEngine(&mockEngine{name: "aider"}),
		WithTicketing(newMockTicketing(nil)),
		WithJobBuilder(&mockJobBuilder{}),
		WithK8sClient(k8s),
		WithNamespace("test-ns"),
		WithTaskRunStore(store),
		WithTournamentCoordinator(coordinator),
	)
	ticket := ticketing.Ticket{ID: "TICKET-T", Title: "Pick the best fix", RepoURL: "https://github.com/org/repo"}

	require.NoError(t, r.ProcessTicket(ctx, ticket))
	runs, err := store.List(ctx)
	require.NoError(t, err)
	require.Len(t, runs, 2)
	tournamentID := runs[0].TournamentID
	require.NotEmpty(t, tournamentID, "candidates must record their tournament")
	for _, tr := range runs {
		_, err := coordinator.OnCandidateComplete(ctx, tournamentID, &tournament.CandidateResult{TaskRunID: tr.ID, Engine: tr.CurrentEngine, Success: true})
		require.NoError(t, err)
	}
	r.launchJudge(ctx, tournamentID)

	judgeRun := r.taskRuns["TICKET-T-judge"]
	require.NotNil(t, judgeRun)
	assert.Equal(t, "claude-code", judgeRun.CurrentEngine)
	assert.Equal(t, judgeRun.ID, judge.lastTask.TaskRunID)
	runs, err = store.List(ctx)
	require.NoError(t, err)
	require.Len(t, runs, 3, "two candidates and a judge")
	for _, tr := range runs {
		assert.Equal(t, tournamentID, tr.TournamentID, "run %s", tr.ID)
	}

	restarted := NewReconciler(cfg, testLogger(), WithTaskRunStore(store), WithK8sClient(k8s), WithNamespace("test-ns"))
	got := restarted.adoptRunningJobs(ctx, runs, nil)

	assert.Equal(t, jobRecoveryCounts{tournament: 3}, got)
	assert.Empty(t, restarted.taskRuns)
	assert.Equal(t, 3, restarted.activeJobCount())
}

// TestTick_HoldsNewWorkUntilRecovered checks that while recovery is
// incomplete no ticket is picked up, because the concurrency limit cannot
// yet see every running Job, and that work resumes once it completes.
func TestTick_HoldsNewWorkUntilRecovered(t *testing.T) {
	ctx := context.Background()
	store := taskrun.NewMemoryStore()
	require.NoError(t, store.Save(ctx, runningRun("tr-old", "OLD-1", "job-old", time.Now())))

	k8s := fake.NewSimpleClientset(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "job-old", Namespace: "test-ns"}})
	apiDown := true
	k8s.PrependReactor("get", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		if apiDown {
			return true, nil, errors.New("api server unavailable")
		}
		return false, nil, nil
	})
	ticket := ticketing.Ticket{ID: "TICKET-1", Title: "Fix the bug", Description: "Login fails", RepoURL: "https://github.com/org/repo", Labels: []string{"osmia"}}
	tb := newMockTicketing([]ticketing.Ticket{ticket})
	r := NewReconciler(testConfig(), testLogger(),
		WithEngine(&mockEngine{name: "claude-code"}),
		WithTicketing(tb),
		WithJobBuilder(&mockJobBuilder{}),
		WithK8sClient(k8s),
		WithNamespace("test-ns"),
		WithTaskRunStore(store),
	)

	assert.False(t, r.tick(ctx, false))
	assert.Empty(t, tb.markedProgress, "no new work while recovery is incomplete")

	apiDown = false
	assert.True(t, r.tick(ctx, false))
	assert.Contains(t, tb.markedProgress, "TICKET-1")
	_, adopted := r.GetTaskRun("OLD-1")
	assert.True(t, adopted)
}

func TestWebhookStartWaitsForRetrySettlement(t *testing.T) {
	ctx := context.Background()
	ticket := ticketing.Ticket{ID: "TICKET-1", Title: "Fix the bug", RepoURL: "https://github.com/org/repo"}
	store := taskrun.NewMemoryStore()
	old := runningRun("tr-old", ticket.ID+"-1", "job-old", time.Now().Add(-time.Minute))
	old.TicketID = ticket.ID
	old.State = taskrun.StateRetrying
	old.PendingJobName = "job-old-r1"
	require.NoError(t, store.Save(ctx, old))

	backend := newMockTicketing([]ticketing.Ticket{ticket})
	var r *Reconciler
	var deliverWebhook func()
	starts, lookups := 0, 0
	client := recoveryLookupClient{
		Interface: fake.NewSimpleClientset(),
		beforeGet: func(name string) error {
			if name != old.PendingJobName {
				return nil
			}
			lookups++
			if deliverWebhook != nil {
				deliverWebhook()
			}
			assert.Empty(t, backend.markedProgress, "a webhook must not launch work during recovery")
			if lookups == 1 {
				return errors.New("api server unavailable")
			}
			return nil
		},
	}
	r = NewReconciler(testConfig(), testLogger(),
		WithTaskRunStore(store), WithK8sClient(client), WithNamespace("test-ns"),
		WithEngine(&mockEngine{name: "claude-code"}), WithJobBuilder(&mockJobBuilder{}), WithTicketing(backend),
		WithJobsRecovered(func() {
			starts++
			stored, err := store.Get(ctx, old.ID)
			require.NoError(t, err)
			assert.Equal(t, taskrun.StateFailed, stored.State)
			assert.Equal(t, []string{ticket.ID}, backend.markedFailed)
			deliverWebhook = func() { require.NoError(t, r.ProcessTicket(ctx, ticket)) }
		}),
	)

	runThroughRecovery(t, r)

	assert.Equal(t, 2, lookups)
	assert.Equal(t, 1, starts)
	assert.Equal(t, []string{ticket.ID}, backend.markedProgress, "polling picks up the ticket")
}

type recoveryLookupClient struct {
	kubernetes.Interface
	beforeGet func(string) error
}

func (c recoveryLookupClient) BatchV1() batchclient.BatchV1Interface {
	return recoveryLookupBatch{BatchV1Interface: c.Interface.BatchV1(), beforeGet: c.beforeGet}
}

type recoveryLookupBatch struct {
	batchclient.BatchV1Interface
	beforeGet func(string) error
}

func (c recoveryLookupBatch) Jobs(namespace string) batchclient.JobInterface {
	return recoveryLookupJobs{JobInterface: c.BatchV1Interface.Jobs(namespace), beforeGet: c.beforeGet}
}

type recoveryLookupJobs struct {
	batchclient.JobInterface
	beforeGet func(string) error
}

func (c recoveryLookupJobs) Get(ctx context.Context, name string, opts metav1.GetOptions) (*batchv1.Job, error) {
	if err := c.beforeGet(name); err != nil {
		return nil, err
	}
	return c.JobInterface.Get(ctx, name, opts)
}

// TestResolvePreStartApproval_RecordsTicket checks a run launched after an
// approval carries its ticket, so re-adopting it after a restart does not
// rebuild an empty ticket.
func TestResolvePreStartApproval_RecordsTicket(t *testing.T) {
	ctx := context.Background()
	store := taskrun.NewMemoryStore()
	ticket := ticketing.Ticket{ID: "TICKET-A", Title: "Gated work", Description: "Needs approval", RepoURL: "https://github.com/org/repo", Labels: []string{"osmia-plugins:build"}}
	r := NewReconciler(testConfig(), testLogger(),
		WithEngine(&mockEngine{name: "claude-code"}),
		WithTicketing(newMockTicketing(nil)),
		WithJobBuilder(&mockJobBuilder{}),
		WithK8sClient(fake.NewSimpleClientset()),
		WithNamespace("test-ns"),
		WithTaskRunStore(store),
	)
	tr := taskrun.New("tr-a", "TICKET-A-1", "TICKET-A", "claude-code")
	tr.RepoURL = ticket.RepoURL
	require.NoError(t, tr.Transition(taskrun.StateNeedsHuman))
	r.taskRuns[tr.IdempotencyKey] = tr
	r.ticketCache[ticket.ID] = ticket

	require.NoError(t, r.resolvePreStartApproval(ctx, tr))

	stored, err := store.Get(ctx, "tr-a")
	require.NoError(t, err)
	assert.Equal(t, "Gated work", stored.TicketTitle)
	assert.Equal(t, "Needs approval", stored.TicketDescription)
	assert.Equal(t, ticket.Labels, stored.TicketLabels)
	assert.Equal(t, "https://github.com/org/repo", stored.RepoURL)
}

// TestResolvePodName_RetriesListErrors checks a passing API error while
// listing pods does not end the stream reader: the lookup backs off and tries
// again. Before, the reader exited and nothing restarted it, so the Job's
// result was never read.
func TestResolvePodName_RetriesListErrors(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "agent-pod",
			Namespace: recoveryNamespace,
			Labels:    map[string]string{batchv1.JobNameLabel: "osmia-tr-1"},
		},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name:  "agent",
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}},
	})
	failures := 2
	client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failures == 0 {
			return false, nil, nil
		}
		failures--
		return true, nil, errors.New("api server unavailable")
	})
	r := NewReconciler(&config.Config{}, testLogger(), WithK8sClient(client), WithNamespace(recoveryNamespace))
	r.podLookupBackoff = time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	got, err := r.resolveAgentPod(ctx, "osmia-tr-1")

	require.NoError(t, err)
	assert.Equal(t, "agent-pod", got.Name)
	assert.Zero(t, failures, "both failed lists were retried")
}

func TestStartupWaitsForSuccessfulRecovery(t *testing.T) {
	store := &startupRecoveryStore{
		MemoryStore: taskrun.NewMemoryStore(),
		retrying:    make(chan struct{}),
		proceed:     make(chan struct{}),
	}
	ready := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store),
		WithK8sClient(fake.NewSimpleClientset()), WithTicketing(newMockTicketing(nil)),
		WithStartupReady(func() { close(ready) }))

	done := make(chan error, 1)
	go func() { done <- r.Run(ctx, time.Millisecond) }()
	select {
	case <-store.retrying:
	case <-ctx.Done():
		t.Fatal("startup did not retry recovery")
	}
	select {
	case <-ready:
		t.Fatal("startup opened admission before recovery succeeded")
	default:
	}
	close(store.proceed)
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("startup did not open admission after recovery")
	}
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

type startupRecoveryStore struct {
	*taskrun.MemoryStore
	calls    int
	retrying chan struct{}
	proceed  chan struct{}
}

func (s *startupRecoveryStore) List(ctx context.Context) ([]*taskrun.TaskRun, error) {
	s.calls++
	switch s.calls {
	case 1:
		return nil, errors.New("store unavailable")
	case 2:
		close(s.retrying)
	}
	select {
	case <-s.proceed:
		return s.MemoryStore.List(ctx)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestRecoveredTournamentReleasesAdmissionWhenJobCompletes(t *testing.T) {
	ctx := t.Context()
	store := taskrun.NewMemoryStore()
	run := runningRun("tr-candidate", "k1", "candidate", time.Now())
	run.TournamentID = "past-tournament"
	require.NoError(t, store.Save(ctx, run))
	client := fake.NewSimpleClientset(agentJob(run.JobName))
	cfg := testConfig()
	cfg.Engines.Default = "codex"
	cfg.GuardRails.MaxConcurrentJobs = 1
	waiting := ticketing.Ticket{ID: "next", RepoURL: "https://github.com/org/repo"}
	ticketBackend := newMockTicketing([]ticketing.Ticket{waiting})
	r := NewReconciler(cfg, testLogger(), WithTaskRunStore(store), WithK8sClient(client),
		WithNamespace(recoveryNamespace), WithEngine(&mockEngine{name: "codex"}),
		WithJobBuilder(jobbuilder.NewJobBuilder(recoveryNamespace)), WithTicketing(ticketBackend))

	baseline := testutil.ToFloat64(metrics.ActiveJobs)
	require.True(t, r.restoreRunningJobs(ctx))
	assert.Equal(t, baseline+1, testutil.ToFloat64(metrics.ActiveJobs))
	require.True(t, r.restoreRunningJobs(ctx))
	assert.Equal(t, baseline+1, testutil.ToFloat64(metrics.ActiveJobs))
	require.NoError(t, r.reconcileOnce(ctx))
	assert.Empty(t, ticketBackend.markedProgress)
	jobs := client.BatchV1().Jobs(recoveryNamespace)
	job, err := jobs.Get(ctx, run.JobName, metav1.GetOptions{})
	require.NoError(t, err)
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	_, err = jobs.UpdateStatus(ctx, job, metav1.UpdateOptions{})
	require.NoError(t, err)

	require.True(t, r.tick(ctx, true))
	stored, err := store.Get(ctx, run.ID)
	require.NoError(t, err)
	assert.True(t, stored.IsTerminal())
	assert.Equal(t, baseline+1, testutil.ToFloat64(metrics.ActiveJobs), "only the next story counts after the candidate finishes")
	assert.Equal(t, []string{waiting.ID}, ticketBackend.markedProgress)
}

func TestMissingTournamentJobReleasesAdmissionAfterTerminalSaveRetry(t *testing.T) {
	ctx := t.Context()
	store := &failedRunSaveInterrupt{MemoryStore: taskrun.NewMemoryStore()}
	run := runningRun("tr-candidate", "k1", "candidate", time.Now())
	run.TournamentID = "past-tournament"
	require.NoError(t, store.Save(ctx, run))
	client := fake.NewSimpleClientset(agentJob(run.JobName))
	cfg := testConfig()
	cfg.Engines.Default = "codex"
	cfg.GuardRails.MaxConcurrentJobs = 1
	backend := newMockTicketing(nil)
	r := NewReconciler(cfg, testLogger(), WithTaskRunStore(store), WithK8sClient(client),
		WithNamespace(recoveryNamespace), WithEngine(&mockEngine{name: "codex"}),
		WithJobBuilder(jobbuilder.NewJobBuilder(recoveryNamespace)), WithTicketing(backend))

	baseline := testutil.ToFloat64(metrics.ActiveJobs)
	t.Cleanup(func() { r.releaseUncoordinatedTournamentJob(run.ID) })
	require.True(t, r.recoverJobs(ctx))
	next := keyedStory("next", "", time.Now())
	require.ErrorIs(t, r.AdmitTicket(ctx, next), webhook.ErrTicketsAtCapacity)
	require.NoError(t, client.BatchV1().Jobs(recoveryNamespace).Delete(ctx, run.JobName, metav1.DeleteOptions{}))

	require.False(t, r.recoverJobs(ctx))
	require.True(t, r.recoverJobs(ctx))
	saved, err := store.Get(ctx, run.ID)
	require.NoError(t, err)
	require.True(t, saved.IsTerminal())
	assert.Equal(t, baseline, testutil.ToFloat64(metrics.ActiveJobs))
	require.NoError(t, r.AdmitTicket(ctx, next))
	assert.Equal(t, []string{next.ID}, backend.markedProgress)
}

type fetchingShortcut struct {
	*mockTicketing
	key string
}

func (s fetchingShortcut) FetchTicket(_ context.Context, id string) (ticketing.Ticket, error) {
	return keyedStory(id, s.key, time.Now()), nil
}

func TestRecoveryKeysOrSettlesApprovalHeldBeforeKeyedMode(t *testing.T) {
	for _, tt := range []struct {
		name    string
		key     string
		claimed bool
	}{
		{name: "legacy approval", key: "shared"},
		{name: "claimed approval", key: "shared", claimed: true},
		{name: "approval missing field"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			store := taskrun.NewMemoryStore()
			tr := runningRun("tr-approval", "k1", "", time.Now())
			tr.State = taskrun.StateNeedsHuman
			tr.ApprovalGateType = "pre_start"
			tr.Claimed = tt.claimed
			require.NoError(t, store.Save(ctx, tr))
			cfg := testConfig()
			cfg.Concurrency.KeyFrom = &config.ConcurrencyKeySource{CustomField: "Use Case"}
			r := NewReconciler(cfg, testLogger(), WithTaskRunStore(store),
				WithK8sClient(fake.NewSimpleClientset()),
				WithTicketing(fetchingShortcut{mockTicketing: newMockTicketing(nil), key: tt.key}))

			require.True(t, r.restoreRunningJobs(ctx))
			stored, err := store.Get(ctx, tr.ID)
			require.NoError(t, err)
			_, tracked := r.GetTaskRun(tr.IdempotencyKey)
			if tt.key == "" {
				assert.True(t, stored.IsTerminal())
				assert.False(t, tracked)
				return
			}
			assert.True(t, tracked)
			assert.Equal(t, tt.key, stored.ConcurrencyKey)
			waiting := taskrun.New("tr-waiting", "another-story", "another-story", "codex")
			waiting.ConcurrencyKey = tt.key
			claimed, err := store.Claim(ctx, waiting, 5)
			require.NoError(t, err)
			assert.False(t, claimed)
		})
	}
}

func TestRecoveredApprovalWaitsForActiveStoryClaim(t *testing.T) {
	ctx := t.Context()
	store, err := taskrun.NewSQLiteStore(ctx, ":memory:", testLogger())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	now := time.Now()
	waiting := runningRun("approval", "k-approval", "", now.Add(-time.Hour))
	waiting.State = taskrun.StateNeedsHuman
	waiting.ApprovalGateType = "pre_start"
	waiting.Engine = "codex"
	waiting.CurrentEngine = "codex"
	live := runningRun("live", "k-live", "job-live", now)
	require.NoError(t, store.Save(ctx, waiting))
	require.NoError(t, store.Save(ctx, live))
	cfg := testConfig()
	cfg.Engines.Default = "codex"
	cfg.Concurrency.KeyFrom = &config.ConcurrencyKeySource{CustomField: "Use Case"}
	backend := fetchingShortcut{mockTicketing: newMockTicketing(nil), key: "shared"}
	client := fake.NewSimpleClientset(agentJob(live.JobName))
	r := NewReconciler(cfg, testLogger(), WithTaskRunStore(store), WithK8sClient(client),
		WithNamespace(recoveryNamespace), WithTicketing(backend), WithEngine(&mockEngine{name: "codex"}),
		WithJobBuilder(jobbuilder.NewJobBuilder(recoveryNamespace)))

	require.True(t, r.restoreRunningJobs(ctx))
	saved, err := store.Get(ctx, waiting.ID)
	require.NoError(t, err)
	assert.False(t, saved.Claimed)
	assert.Equal(t, taskrun.StateNeedsHuman, saved.State)
	assert.Error(t, r.ResolveApproval(ctx, waiting.ID, true, "reviewer"))
	jobs := client.BatchV1().Jobs(recoveryNamespace)
	list, err := jobs.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 1)

	original := list.Items[0]
	original.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	_, err = jobs.UpdateStatus(ctx, &original, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.True(t, r.tick(ctx, true))
	require.True(t, r.tick(ctx, true))
	require.NoError(t, r.ResolveApproval(ctx, waiting.ID, true, "reviewer"))
	saved, err = store.Get(ctx, waiting.ID)
	require.NoError(t, err)
	assert.True(t, saved.Claimed)
	assert.Equal(t, "shared", saved.ConcurrencyKey)
	assert.Equal(t, taskrun.StateRunning, saved.State)
}

func TestRecoveryReclaimsLegacyContinuationApprovalsOneAtATime(t *testing.T) {
	stores := map[string]func(*testing.T) taskrun.TaskRunStore{
		"memory": func(*testing.T) taskrun.TaskRunStore { return taskrun.NewMemoryStore() },
		"sqlite": func(t *testing.T) taskrun.TaskRunStore {
			store, err := taskrun.NewSQLiteStore(t.Context(), ":memory:", testLogger())
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, store.Close()) })
			return store
		},
	}
	for name, open := range stores {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			store := open(t)
			now := time.Now()
			first := runningRun("approval-first", "first", "previous-first-job", now.Add(-time.Minute))
			second := runningRun("approval-second", "second", "previous-second-job", now)
			for _, tr := range []*taskrun.TaskRun{first, second} {
				tr.State = taskrun.StateNeedsHuman
				tr.ApprovalGateType = "continuation"
				require.NoError(t, store.Save(ctx, tr))
			}
			cfg := testConfig()
			cfg.GuardRails.MaxConcurrentJobs = 1
			backend := newMockTicketing(nil)
			r := NewReconciler(cfg, testLogger(), WithTaskRunStore(store), WithTicketing(backend),
				WithK8sClient(fake.NewSimpleClientset()))

			require.True(t, r.recoverJobs(ctx))
			_, tracked := r.GetTaskRun(second.IdempotencyKey)
			assert.False(t, tracked, "the second approval must wait for capacity")
			require.NoError(t, r.ResolveApproval(ctx, first.ID, false, "reviewer"))
			require.True(t, r.recoverJobs(ctx))
			require.NoError(t, r.ResolveApproval(ctx, second.ID, false, "reviewer"))
			assert.Equal(t, []string{first.TicketID, second.TicketID}, backend.markedFailed)
		})
	}
}

func TestRecoverUnconfirmedRerunReplacesOlderTerminalEntry(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	store := taskrun.NewMemoryStore()
	old := runningRun("old", "k1", "old-job", now.Add(-time.Hour))
	old.State = taskrun.StateSucceeded
	rerun := runningRun("new", "k1", "", now)
	rerun.State = taskrun.StateQueued
	rerun.Claimed = true
	rerun.PendingJobName = "new-job"
	require.NoError(t, store.Save(ctx, old))
	require.NoError(t, store.Save(ctx, rerun))
	r := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store),
		WithK8sClient(fake.NewSimpleClientset(agentJob(rerun.PendingJobName))), WithNamespace(recoveryNamespace))
	r.taskRuns[old.IdempotencyKey] = old

	require.True(t, r.restoreRunningJobs(ctx))
	got, ok := r.GetTaskRun(rerun.IdempotencyKey)
	require.True(t, ok)
	assert.Equal(t, rerun.ID, got.ID)
	assert.Equal(t, taskrun.StateRunning, got.State)
}

func TestRecoveryRetriesStoryProgressAfterInterruptedAdoption(t *testing.T) {
	ctx := t.Context()
	tr := runningRun("tr-live", "k-live", "", time.Now())
	tr.State = taskrun.StateQueued
	tr.Claimed = true
	tr.PendingJobName = "job-live"
	store := &relaunchInterruptStore{MemoryStore: taskrun.NewMemoryStore()}
	require.NoError(t, store.Save(ctx, tr))
	store.interruptRunningSave = true
	client := fake.NewSimpleClientset(agentJob(tr.PendingJobName))
	backend := newMockTicketing(nil)
	restart := func() *Reconciler {
		return NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store), WithTicketing(backend),
			WithK8sClient(client), WithNamespace(recoveryNamespace))
	}

	require.False(t, restart().restoreRunningJobs(ctx))
	saved, err := store.Get(ctx, tr.ID)
	require.NoError(t, err)
	require.Equal(t, tr.PendingJobName, saved.PendingJobName)

	require.True(t, restart().restoreRunningJobs(ctx))
	require.True(t, restart().restoreRunningJobs(ctx))
	assert.Len(t, backend.markedProgress, 2, "a confirmed run does not repeat the progress update")
}

func TestRecoveryAdoptsJobWhenStoryProgressFails(t *testing.T) {
	for _, tc := range []struct {
		name         string
		statuses     []int
		finishJob    bool
		wantAttempts int32
	}{
		{name: "story deleted before retry", statuses: []int{http.StatusServiceUnavailable, http.StatusNotFound}, wantAttempts: 2},
		{name: "job finished", statuses: []int{http.StatusServiceUnavailable}, finishJob: true, wantAttempts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			tr := runningRun("tr-live", "k-live", "", time.Now())
			tr.State = taskrun.StateQueued
			tr.Claimed = true
			tr.PendingJobName = "job-live"
			store := taskrun.NewMemoryStore()
			require.NoError(t, store.Save(ctx, tr))
			job := agentJob(tr.PendingJobName)
			client := fake.NewSimpleClientset(job)
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch req.Method + " " + req.URL.Path {
				case "GET /member":
					_, _ = fmt.Fprint(w, `{"id":"osmia"}`)
					return
				case "GET /stories/" + tr.TicketID + "/comments":
					_, _ = fmt.Fprint(w, "[]")
					return
				}
				if req.URL.Path == "/stories/"+tr.TicketID+"/labels" {
					if attempt := int(attempts.Add(1)); attempt <= len(tc.statuses) {
						w.WriteHeader(tc.statuses[attempt-1])
					}
				}
				_, _ = fmt.Fprint(w, "{}")
			}))
			defer server.Close()
			backend := shortcut.NewShortcutBackend("test-token", 1, testLogger(), shortcut.WithBaseURL(server.URL))
			restart := func(options ...ReconcilerOption) *Reconciler {
				return NewReconciler(testConfig(), testLogger(), append([]ReconcilerOption{
					WithTaskRunStore(store), WithTicketing(backend), WithK8sClient(client), WithNamespace(recoveryNamespace),
				}, options...)...)
			}

			startupCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			r := restart(WithStartupReady(cancel))
			require.ErrorIs(t, r.Run(startupCtx, time.Hour), context.Canceled, "startup recovery should signal readiness")
			got, ok := r.GetTaskRun(tr.IdempotencyKey)
			require.True(t, ok)
			assert.Equal(t, taskrun.StateRunning, got.State)
			assert.Equal(t, job.Name, got.JobName)
			assert.Empty(t, got.PendingJobName)
			assert.EqualValues(t, 1, attempts.Load())

			r = restart()
			require.True(t, r.restoreRunningJobs(ctx))
			assert.EqualValues(t, 1, attempts.Load())
			if tc.finishJob {
				job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
				_, err := client.BatchV1().Jobs(recoveryNamespace).UpdateStatus(ctx, job, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			require.True(t, r.tick(ctx, true))
			if tc.finishJob {
				saved, err := store.Get(ctx, tr.ID)
				require.NoError(t, err)
				require.True(t, saved.IsTerminal())
			}
			require.True(t, r.tick(ctx, true))
			r = restart()
			require.True(t, r.restoreRunningJobs(ctx))
			require.True(t, r.tick(ctx, true))
			assert.Equal(t, tc.wantAttempts, attempts.Load())
		})
	}
}

func TestRecoveryDoesNotRepeatStartCommentWhenStoryProgressStalls(t *testing.T) {
	previous := recoveredStatusUpdateTimeout
	recoveredStatusUpdateTimeout = 50 * time.Millisecond
	t.Cleanup(func() { recoveredStatusUpdateTimeout = previous })

	ctx := t.Context()
	tr := runningRun("tr-stall", "k-stall", "", time.Now())
	tr.State = taskrun.StateQueued
	tr.Claimed = true
	tr.PendingJobName = "job-stall"
	store := taskrun.NewMemoryStore()
	require.NoError(t, store.Save(ctx, tr))
	client := fake.NewSimpleClientset(agentJob(tr.PendingJobName))

	comments := []map[string]string{}
	var statusAttempts int
	transport := jobCreateTransport(func(req *http.Request) (*http.Response, error) {
		body := "{}"
		switch req.Method + " " + req.URL.Path {
		case "GET /member":
			body = `{"id":"osmia"}`
		case "GET /stories/" + tr.TicketID + "/comments":
			payload, err := json.Marshal(comments)
			require.NoError(t, err)
			body = string(payload)
		case "POST /stories/" + tr.TicketID + "/comments":
			var comment map[string]string
			require.NoError(t, json.NewDecoder(req.Body).Decode(&comment))
			comment["author_id"] = "osmia"
			comments = append(comments, comment)
		case "GET /workflows":
			body = `[{"id":1,"states":[{"id":1,"name":"Ready"},{"id":2,"name":"In Progress"}]}]`
		case "GET /stories/" + tr.TicketID:
			body = `{"workflow_state_id":1}`
		case "PUT /stories/" + tr.TicketID:
			statusAttempts++
			if statusAttempts == 1 {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
		case "GET /search/stories":
			body = `{"data":[]}`
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	restart := func(options ...ReconcilerOption) *Reconciler {
		backend := shortcut.NewShortcutBackend("test-token", 1, testLogger(), shortcut.WithBaseURL("https://shortcut.invalid"),
			shortcut.WithHTTPClient(&http.Client{Transport: transport}), shortcut.WithInProgressStateName("In Progress"))
		require.NoError(t, backend.Init(ctx))
		return NewReconciler(testConfig(), testLogger(), append([]ReconcilerOption{
			WithTaskRunStore(store), WithTicketing(backend), WithK8sClient(client), WithNamespace(recoveryNamespace),
		}, options...)...)
	}

	startupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	r := restart(WithStartupReady(cancel))
	require.ErrorIs(t, r.Run(startupCtx, time.Hour), context.Canceled, "a stalled status update must not hold startup")
	saved, err := store.Get(ctx, tr.ID)
	require.NoError(t, err)
	require.Equal(t, taskrun.StateRunning, saved.State)
	require.True(t, saved.PendingMarkInProgress)
	require.Equal(t, 1, statusAttempts)
	require.Len(t, comments, 1)

	r = restart()
	require.True(t, r.restoreRunningJobs(ctx))
	require.True(t, r.tick(ctx, true))
	saved, err = store.Get(ctx, tr.ID)
	require.NoError(t, err)
	assert.False(t, saved.PendingMarkInProgress)
	assert.Equal(t, 2, statusAttempts)
	assert.Len(t, comments, 1)
}

func TestRecoveryRetriesStartCommentWithoutMovingStory(t *testing.T) {
	ctx := t.Context()
	tr := runningRun("tr-stall", "k-stall", "", time.Now())
	tr.State = taskrun.StateQueued
	tr.Claimed = true
	tr.PendingJobName = "job-stall"
	store := taskrun.NewMemoryStore()
	require.NoError(t, store.Save(ctx, tr))
	client := fake.NewSimpleClientset(agentJob(tr.PendingJobName))

	comments := []map[string]string{}
	state := 1
	var commentAttempts int
	transport := jobCreateTransport(func(req *http.Request) (*http.Response, error) {
		body := "{}"
		switch req.Method + " " + req.URL.Path {
		case "GET /member":
			body = `{"id":"osmia"}`
		case "GET /stories/" + tr.TicketID + "/comments":
			payload, err := json.Marshal(comments)
			require.NoError(t, err)
			body = string(payload)
		case "POST /stories/" + tr.TicketID + "/comments":
			commentAttempts++
			if commentAttempts == 1 {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			}
			var comment map[string]string
			require.NoError(t, json.NewDecoder(req.Body).Decode(&comment))
			comment["author_id"] = "osmia"
			comments = append(comments, comment)
		case "GET /workflows":
			body = `[{"id":1,"states":[{"id":1,"name":"Ready"},{"id":2,"name":"In Progress"},{"id":3,"name":"Review"}]}]`
		case "GET /stories/" + tr.TicketID:
			body = fmt.Sprintf(`{"workflow_state_id":%d}`, state)
		case "PUT /stories/" + tr.TicketID:
			var update map[string]int
			require.NoError(t, json.NewDecoder(req.Body).Decode(&update))
			state = update["workflow_state_id"]
		case "GET /search/stories":
			body = `{"data":[]}`
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	restart := func(options ...ReconcilerOption) *Reconciler {
		backend := shortcut.NewShortcutBackend("test-token", 1, testLogger(), shortcut.WithBaseURL("https://shortcut.invalid"),
			shortcut.WithHTTPClient(&http.Client{Transport: transport}), shortcut.WithInProgressStateName("In Progress"))
		require.NoError(t, backend.Init(ctx))
		return NewReconciler(testConfig(), testLogger(), append([]ReconcilerOption{
			WithTaskRunStore(store), WithTicketing(backend), WithK8sClient(client), WithNamespace(recoveryNamespace),
		}, options...)...)
	}

	r := restart()
	require.True(t, r.restoreRunningJobs(ctx))
	saved, err := store.Get(ctx, tr.ID)
	require.NoError(t, err)
	require.Equal(t, taskrun.StateRunning, saved.State)
	require.True(t, saved.PendingStartComment)
	require.Equal(t, 2, state)
	require.Empty(t, comments)
	state = 3

	r = restart()
	require.True(t, r.restoreRunningJobs(ctx))
	require.True(t, r.tick(ctx, true))
	saved, err = store.Get(ctx, tr.ID)
	require.NoError(t, err)
	assert.False(t, saved.PendingStartComment)
	assert.Equal(t, 3, state)
	assert.Len(t, comments, 1)
}

type recoveryTicketBackend struct {
	*mockTicketing
	fetch func() error
	mark  func()
}

func (s recoveryTicketBackend) FetchTicket(_ context.Context, id string) (ticketing.Ticket, error) {
	return keyedStory(id, "shared", time.Now()), s.fetch()
}

func (s recoveryTicketBackend) MarkInProgress(ctx context.Context, id string) error {
	s.mark()
	return s.mockTicketing.MarkInProgress(ctx, id)
}

func TestRecoveryAdoptsJobForDeletedStory(t *testing.T) {
	store := taskrun.NewMemoryStore()
	tr := runningRun("tr-deleted", "deleted-1", "job-deleted", time.Now())
	require.NoError(t, store.Save(t.Context(), tr))
	cfg := testConfig()
	cfg.Concurrency.KeyFrom = &config.ConcurrencyKeySource{CustomField: "Use Case"}
	backend := recoveryTicketBackend{mockTicketing: newMockTicketing(nil), fetch: func() error {
		return fmt.Errorf("fetch failed: %w", ticketing.HTTPStatusError(http.StatusNotFound))
	}}
	r := NewReconciler(cfg, testLogger(), WithTicketing(backend), WithTaskRunStore(store),
		WithK8sClient(fake.NewSimpleClientset(agentJob(tr.JobName))), WithNamespace(recoveryNamespace))

	require.True(t, r.tick(t.Context(), false))
	assert.Equal(t, 1, r.activeJobCount())
}

func TestRecoveryDoesNotLockAdmissionDuringTicketCalls(t *testing.T) {
	store := taskrun.NewMemoryStore()
	tr := runningRun("tr-pending", "pending-1", "", time.Now())
	tr.State = taskrun.StateQueued
	tr.Claimed = true
	tr.PendingJobName = "job-pending"
	require.NoError(t, store.Save(t.Context(), tr))
	cfg := testConfig()
	cfg.Concurrency.KeyFrom = &config.ConcurrencyKeySource{CustomField: "Use Case"}
	var r *Reconciler
	checkAdmissionLock := func() {
		assert.False(t, r.jobsRecovered.Load())
		if assert.True(t, r.admissionMu.TryLock()) {
			r.admissionMu.Unlock()
		}
	}
	backend := recoveryTicketBackend{mockTicketing: newMockTicketing(nil), mark: checkAdmissionLock, fetch: func() error {
		checkAdmissionLock()
		return nil
	}}
	r = NewReconciler(cfg, testLogger(), WithTicketing(backend), WithTaskRunStore(store),
		WithK8sClient(fake.NewSimpleClientset(agentJob(tr.PendingJobName))), WithNamespace(recoveryNamespace))
	r.jobsRecovered.Store(true)

	require.True(t, r.tick(t.Context(), false))
	assert.Equal(t, []string{tr.TicketID}, backend.markedProgress)
}

func TestRecoveryReportsMissingRunningJobOnStory(t *testing.T) {
	store := taskrun.NewMemoryStore()
	tr := runningRun("tr-missing", "missing-1", "job-missing", time.Now())
	tr.Claimed = true
	require.NoError(t, store.Save(t.Context(), tr))
	backend := newMockTicketing(nil)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	r := NewReconciler(testConfig(), logger, WithTicketing(backend), WithTaskRunStore(store),
		WithK8sClient(fake.NewSimpleClientset()), WithNamespace(recoveryNamespace))

	require.True(t, r.restoreRunningJobs(t.Context()))
	require.True(t, r.restoreRunningJobs(t.Context()))
	assert.Equal(t, []string{tr.TicketID}, backend.markedFailed)
	assert.Contains(t, logs.String(), "task_run_id="+tr.ID)
}

type terminalSaveProbe struct {
	*taskrun.MemoryStore
	onTerminalSave func()
}

func (s terminalSaveProbe) Save(ctx context.Context, tr *taskrun.TaskRun) error {
	if tr.IsTerminal() {
		s.onTerminalSave()
	}
	return s.MemoryStore.Save(ctx, tr)
}

func TestMissingUnconfirmedJobSavesOutsideRunLock(t *testing.T) {
	tr := runningRun("tr-pending", "pending-1", "", time.Now())
	tr.State = taskrun.StateQueued
	tr.PendingJobName = "job-missing"
	var r *Reconciler
	store := terminalSaveProbe{MemoryStore: taskrun.NewMemoryStore(), onTerminalSave: func() {
		if assert.True(t, r.mu.TryRLock()) {
			r.mu.RUnlock()
		}
	}}
	r = NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store),
		WithK8sClient(fake.NewSimpleClientset()), WithNamespace(recoveryNamespace))
	require.True(t, r.adoptTaskRun(tr))

	r.checkRunningJobs(t.Context())

	saved, err := store.Get(t.Context(), tr.ID)
	require.NoError(t, err)
	assert.True(t, saved.IsTerminal())
}

func TestRecoveredPreStartApprovalKeepsPluginLabels(t *testing.T) {
	store := taskrun.NewMemoryStore()
	cfg := testConfig()
	cfg.GuardRails.ApprovalGates = []string{"pre_start"}
	eng := &capturingEngine{mockEngine: mockEngine{name: "claude-code"}}
	restart := func() *Reconciler {
		return NewReconciler(cfg, testLogger(), WithTaskRunStore(store), WithEngine(eng),
			WithTicketing(newMockTicketing(nil)), WithK8sClient(fake.NewSimpleClientset()),
			WithNamespace(recoveryNamespace), WithJobBuilder(jobbuilder.NewJobBuilder(recoveryNamespace)))
	}
	ticket := keyedStory("approval", "", time.Now())
	ticket.Labels = []string{"osmia-plugins:build"}
	require.NoError(t, restart().ProcessTicket(t.Context(), ticket))

	r := restart()
	require.True(t, r.restoreRunningJobs(t.Context()))
	tr, ok := r.GetTaskRun(ticketIdempotencyKey(ticket.ID))
	require.True(t, ok)
	require.NoError(t, r.ResolveApproval(t.Context(), tr.ID, true, "reviewer"))

	assert.Equal(t, ticket.Labels, eng.lastTask.Labels)
}

func TestTournamentSettlesUnusedClaims(t *testing.T) {
	for _, partial := range []bool{false, true} {
		name := "first candidate never launches"
		if partial {
			name = "only first candidate launches"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			cfg := testConfig()
			cfg.Engines.Default = "claude-code"
			cfg.Engines.FallbackEngines = []string{"aider", "codex"}
			cfg.CompetitiveExecution = config.CompetitiveExecutionConfig{Enabled: true, DefaultCandidates: 3}
			cfg.GuardRails.MaxConcurrentJobs = 1
			first, second, third := &mockEngine{name: "claude-code"}, &mockEngine{name: "aider"}, &mockEngine{name: "codex"}
			buildErr := errors.New("spec unavailable")
			if partial {
				second.specErr, third.specErr = buildErr, buildErr
			} else {
				first.specErr = buildErr
			}
			store := taskrun.NewMemoryStore()
			k8s := fake.NewSimpleClientset()
			r := NewReconciler(cfg, testLogger(), WithTaskRunStore(store), WithK8sClient(k8s),
				WithNamespace(recoveryNamespace), WithJobBuilder(jobbuilder.NewJobBuilder(recoveryNamespace)), WithTicketing(newMockTicketing(nil)),
				WithEngine(first), WithEngine(second), WithEngine(third), WithTournamentCoordinator(tournament.NewCoordinator(testLogger())))
			ticket := keyedStory("tournament", "", time.Now())
			baseline := testutil.ToFloat64(metrics.ActiveJobs)
			err := r.ProcessTicket(ctx, ticket)
			if partial {
				require.ErrorContains(t, err, "only 1 tournament candidates launched")
				assert.Equal(t, baseline+1, testutil.ToFloat64(metrics.ActiveJobs))
			} else {
				require.NoError(t, err)
			}
			runs, err := store.ListByTicketID(ctx, ticket.ID)
			require.NoError(t, err)
			for _, tr := range runs {
				if tr.IdempotencyKey != ticketIdempotencyKey(ticket.ID) {
					continue
				}
				if partial {
					require.False(t, tr.IsTerminal())
					r.jobsRecovered.Store(true)
					err := r.AdmitTicket(ctx, keyedStory("waiting", "", time.Now()))
					require.ErrorIs(t, err, webhook.ErrTicketsAtCapacity)
					require.True(t, r.tick(ctx, true))
					jobs := k8s.BatchV1().Jobs(recoveryNamespace)
					job, err := jobs.Get(ctx, tr.JobName, metav1.GetOptions{})
					require.NoError(t, err)
					job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
					_, err = jobs.UpdateStatus(ctx, job, metav1.UpdateOptions{})
					require.NoError(t, err)
					require.True(t, r.tick(ctx, true))
					assert.Zero(t, r.activeJobCount())
					assert.Equal(t, baseline, testutil.ToFloat64(metrics.ActiveJobs))
					tr, err = store.Get(ctx, tr.ID)
					require.NoError(t, err)
				}
				require.True(t, tr.IsTerminal())
				return
			}
			t.Fatal("first tournament candidate has no stored run")
		})
	}
}

func TestRecoverySettlesLegacyMissingJobWithoutFailingStory(t *testing.T) {
	store := taskrun.NewMemoryStore()
	tr := runningRun("tr-legacy", "legacy", "missing", time.Now())
	require.NoError(t, store.Save(t.Context(), tr))
	backend := newMockTicketing(nil)
	r := NewReconciler(testConfig(), testLogger(), WithTicketing(backend), WithTaskRunStore(store),
		WithK8sClient(fake.NewSimpleClientset()), WithNamespace(recoveryNamespace))

	require.True(t, r.restoreRunningJobs(t.Context()))

	saved, err := store.Get(t.Context(), tr.ID)
	require.NoError(t, err)
	assert.True(t, saved.IsTerminal())
	assert.Empty(t, backend.markedFailed)
}

type missingJobReportBackend struct {
	*mockTicketing
	err error
}

func (b *missingJobReportBackend) MarkFailed(ctx context.Context, id, reason string) error {
	if b.err != nil {
		return b.err
	}
	return b.mockTicketing.MarkFailed(ctx, id, reason)
}

func TestRecoveryRetriesMissingJobReportAfterRestart(t *testing.T) {
	ctx := t.Context()
	store := taskrun.NewMemoryStore()
	tr := runningRun("tr-missing", "missing", "gone", time.Now())
	tr.Claimed = true
	require.NoError(t, store.Save(ctx, tr))
	backend := &missingJobReportBackend{mockTicketing: newMockTicketing(nil), err: errors.New("ticket backend unavailable")}
	restart := func() *Reconciler {
		return NewReconciler(testConfig(), testLogger(), WithTicketing(backend), WithTaskRunStore(store),
			WithK8sClient(fake.NewSimpleClientset()), WithNamespace(recoveryNamespace))
	}
	require.True(t, restart().restoreRunningJobs(ctx))
	saved, err := store.Get(ctx, tr.ID)
	require.NoError(t, err)
	assert.True(t, saved.IsTerminal())
	assert.Empty(t, backend.markedFailed)
	require.True(t, saved.PendingMissingJobReport)

	backend.err = nil
	r := restart()
	require.True(t, r.restoreRunningJobs(ctx))
	require.True(t, r.restoreRunningJobs(ctx))
	assert.Equal(t, []string{tr.TicketID}, backend.markedFailed)
}

func TestRecoveryRetriesMissingReplacementJobReportAfterRestart(t *testing.T) {
	ctx := t.Context()
	store := taskrun.NewMemoryStore()
	tr := runningRun("tr-missing", "missing", "gone", time.Now())
	tr.Claimed = true
	tr.State = taskrun.StateRetrying
	tr.PendingJobName = "replacement"
	tr.RetryCount = 1
	tr.MaxRetries = 2
	require.NoError(t, store.Save(ctx, tr))
	backend := &missingJobReportBackend{mockTicketing: newMockTicketing(nil), err: errors.New("ticket backend unavailable")}
	restart := func() *Reconciler {
		return NewReconciler(testConfig(), testLogger(), WithTicketing(backend), WithTaskRunStore(store),
			WithK8sClient(fake.NewSimpleClientset()), WithNamespace(recoveryNamespace))
	}
	require.True(t, restart().restoreRunningJobs(ctx))
	saved, err := store.Get(ctx, tr.ID)
	require.NoError(t, err)
	assert.True(t, saved.IsTerminal())
	assert.Empty(t, backend.markedFailed)
	require.True(t, saved.PendingMissingJobReport)

	backend.err = nil
	r := restart()
	require.True(t, r.restoreRunningJobs(ctx))
	require.True(t, r.restoreRunningJobs(ctx))
	assert.Equal(t, []string{tr.TicketID}, backend.markedFailed)
}

type recoveryKeyLookup struct {
	*mockTicketing
	fetch func(context.Context) error
}

func (b recoveryKeyLookup) FetchTicket(ctx context.Context, id string) (ticketing.Ticket, error) {
	return keyedStory(id, "shared", time.Now()), b.fetch(ctx)
}

func TestRecoveryRetriesTimedOutKeyLookup(t *testing.T) {
	store := taskrun.NewMemoryStore()
	tr := runningRun("tr-live", "live", "agent-job", time.Now())
	require.NoError(t, store.Save(t.Context(), tr))
	cfg := testConfig()
	cfg.Concurrency.KeyFrom = &config.ConcurrencyKeySource{CustomField: "Use Case"}
	timeout := true
	backend := recoveryKeyLookup{mockTicketing: newMockTicketing(nil), fetch: func(ctx context.Context) error {
		deadline, ok := ctx.Deadline()
		assert.True(t, ok)
		assert.WithinDuration(t, time.Now(), deadline, 15*time.Second)
		if timeout {
			return context.DeadlineExceeded
		}
		return nil
	}}
	r := NewReconciler(cfg, testLogger(), WithTicketing(backend), WithTaskRunStore(store),
		WithK8sClient(fake.NewSimpleClientset(agentJob(tr.JobName))), WithNamespace(recoveryNamespace))

	assert.False(t, r.restoreRunningJobs(t.Context()))
	_, adopted := r.GetTaskRun(tr.IdempotencyKey)
	assert.False(t, adopted)
	timeout = false
	require.True(t, r.restoreRunningJobs(t.Context()))
	saved, err := store.Get(t.Context(), tr.ID)
	require.NoError(t, err)
	assert.Equal(t, "shared", saved.ConcurrencyKey)
}

func TestRecoveryRetriesTimedOutJobLookup(t *testing.T) {
	ctx := t.Context()
	store := taskrun.NewMemoryStore()
	tr := runningRun("tr-live", "live", "agent-job", time.Now())
	tr.Claimed = true
	require.NoError(t, store.Save(ctx, tr))
	timeout := true
	client, err := kubernetes.NewForConfig(&rest.Config{
		Host: "http://kubernetes.invalid",
		Transport: jobCreateTransport(func(req *http.Request) (*http.Response, error) {
			deadline, ok := req.Context().Deadline()
			if assert.True(t, ok, "recovery job lookup must have a deadline") {
				assert.WithinDuration(t, time.Now().Add(5*time.Second), deadline, time.Second)
			}
			if timeout {
				return nil, context.DeadlineExceeded
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"kind":"Job","apiVersion":"batch/v1","metadata":{"name":"agent-job"}}`)),
			}, nil
		}),
	})
	require.NoError(t, err)
	backend := newMockTicketing(nil)
	r := NewReconciler(testConfig(), testLogger(), WithTicketing(backend), WithTaskRunStore(store),
		WithK8sClient(client), WithNamespace(recoveryNamespace))

	require.False(t, r.restoreRunningJobs(ctx))
	saved, err := store.Get(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, taskrun.StateRunning, saved.State)
	assert.Empty(t, backend.markedFailed)

	timeout = false
	require.True(t, r.restoreRunningJobs(ctx))
	_, adopted := r.GetTaskRun(tr.IdempotencyKey)
	assert.True(t, adopted)
}

func TestTournamentRecoversUnconfirmedSecondCandidate(t *testing.T) {
	ctx := t.Context()
	cfg := testConfig()
	cfg.Engines.FallbackEngines = []string{"codex"}
	cfg.CompetitiveExecution = config.CompetitiveExecutionConfig{Enabled: true, DefaultCandidates: 2}
	cfg.GuardRails.MaxConcurrentJobs = 1
	store := taskrun.NewMemoryStore()
	client := fake.NewSimpleClientset()
	var delayed *batchv1.Job
	var creates int
	client.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		creates++
		switch creates {
		case 1:
			return true, nil, apierrors.NewBadRequest("first candidate rejected")
		case 2:
			delayed = action.(k8stesting.CreateAction).GetObject().(*batchv1.Job).DeepCopy()
			return true, nil, apierrors.NewTimeoutError("second candidate create timed out", 0)
		default:
			return false, nil, nil
		}
	})
	restart := func() *Reconciler {
		r := NewReconciler(cfg, testLogger(), WithTaskRunStore(store), WithK8sClient(client),
			WithNamespace(recoveryNamespace), WithJobBuilder(jobbuilder.NewJobBuilder(recoveryNamespace)),
			WithTicketing(newMockTicketing(nil)), WithEngine(&mockEngine{name: "claude-code"}), WithEngine(&mockEngine{name: "codex"}),
			WithTournamentCoordinator(tournament.NewCoordinator(testLogger())))
		require.True(t, r.recoverJobs(ctx))
		return r
	}
	r := restart()
	require.ErrorContains(t, r.AdmitTicket(ctx, keyedStory("tournament", "", time.Now())), "only 0 tournament candidates launched")
	require.NotNil(t, delayed)
	next := keyedStory("next", "", time.Now())
	assert.ErrorIs(t, r.AdmitTicket(ctx, next), webhook.ErrTicketsAtCapacity)

	require.NoError(t, client.Tracker().Create(batchv1.SchemeGroupVersion.WithResource("jobs"), delayed, recoveryNamespace))
	r = restart()
	assert.ErrorIs(t, r.AdmitTicket(ctx, next), webhook.ErrTicketsAtCapacity)
	assert.Equal(t, 2, creates)
}

func TestRecoveredLegacyReviewBlocksStoryWithSameUseCase(t *testing.T) {
	ctx := t.Context()
	cfg := testConfig()
	cfg.Concurrency.KeyFrom = &config.ConcurrencyKeySource{CustomField: "Use Case"}
	store := taskrun.NewMemoryStore()
	followUp := runningRun("legacy-follow-up", "review-revision", "review-job", time.Now())
	followUp.State = taskrun.StateQueued
	followUp.ReviewPRURL = mr256
	followUp.ParentTicketID = "parent"
	require.NoError(t, store.Save(ctx, followUp))
	client := fake.NewSimpleClientset(agentJob(followUp.JobName))
	r := NewReconciler(cfg, testLogger(), WithTaskRunStore(store), WithK8sClient(client),
		WithNamespace(recoveryNamespace), WithJobBuilder(jobbuilder.NewJobBuilder(recoveryNamespace)),
		WithTicketing(fetchingShortcut{newMockTicketing(nil), "shared"}), WithEngine(&mockEngine{name: "claude-code"}))

	require.True(t, r.recoverJobs(ctx))
	require.NoError(t, r.AdmitTicket(ctx, keyedStory("different-story", "shared", time.Now())))
	saved, err := store.Get(ctx, followUp.ID)
	require.NoError(t, err)
	assert.Equal(t, taskrun.StateRunning, saved.State)
	assert.Equal(t, "shared", saved.ConcurrencyKey)
	jobs, err := client.BatchV1().Jobs(recoveryNamespace).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Len(t, jobs.Items, 1)
}

func TestRecoveryReportsMissingReplacementDespiteNewerReleaseClaim(t *testing.T) {
	ctx := t.Context()
	store := taskrun.NewMemoryStore()
	run := runningRun("tr-missing", "missing", "gone", time.Now())
	run.State = taskrun.StateRetrying
	run.Claimed = true
	run.PendingJobName = "replacement"
	run.NotificationThreadRef = "thread-ref"
	require.NoError(t, store.Save(ctx, run))
	backend := &missingJobReportBackend{mockTicketing: newMockTicketing(nil), err: errors.New("ticket backend unavailable")}
	notifier := &spyNotifier{}
	r := NewReconciler(testConfig(), testLogger(), WithTicketing(backend), WithTaskRunStore(store), WithNotifier(notifier),
		WithK8sClient(fake.NewSimpleClientset()), WithNamespace(recoveryNamespace))
	require.True(t, r.restoreRunningJobs(ctx))
	saved, err := store.Get(ctx, run.ID)
	require.NoError(t, err)
	require.True(t, saved.PendingMissingJobReport)
	require.Empty(t, notifier.updates)

	release := taskrun.New("release", "release-key", run.TicketID, "command")
	release.MergeRelease = &taskrun.MergeRelease{ClaimedAt: time.Now()}
	release.JobName = "release-job"
	require.NoError(t, release.Transition(taskrun.StateLaunching))
	claimed, err := store.Claim(ctx, release, 1)
	require.NoError(t, err)
	require.True(t, claimed)
	backend.err = nil

	require.True(t, r.restoreRunningJobs(ctx))
	assert.Equal(t, []string{run.TicketID}, backend.markedFailed)
	saved, err = store.Get(ctx, run.ID)
	require.NoError(t, err)
	assert.False(t, saved.PendingMissingJobReport)
	assert.Equal(t, []string{"❌ *Osmia failed:* " + run.TicketID}, notifier.updates)
}

type recoveringStartComment struct {
	*mockTicketing
	commentAttempts int
}

func (b *recoveringStartComment) MarkRunInProgress(ctx context.Context, ticketID, _ string) error {
	if err := b.MarkInProgress(ctx, ticketID); err != nil {
		return err
	}
	return ticketing.ErrRunStartCommentPending
}

func (b *recoveringStartComment) RetryRunStartComment(context.Context, string, string) error {
	b.commentAttempts++
	return nil
}

func TestRecoveredStartCommentSurvivesJobCompletion(t *testing.T) {
	ctx := t.Context()
	store := taskrun.NewMemoryStore()
	run := runningRun("unconfirmed", "story", "", time.Now())
	run.State = taskrun.StateQueued
	run.Claimed = true
	run.PendingJobName = "story-job"
	require.NoError(t, store.Save(ctx, run))
	job := agentJob(run.PendingJobName)
	client := fake.NewSimpleClientset(job)
	backend := &recoveringStartComment{mockTicketing: newMockTicketing(nil)}
	r := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store), WithK8sClient(client),
		WithNamespace(recoveryNamespace), WithTicketing(backend))
	require.True(t, r.recoverJobs(ctx))
	saved, err := store.Get(ctx, run.ID)
	require.NoError(t, err)
	require.True(t, saved.PendingStartComment)

	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	_, err = client.BatchV1().Jobs(recoveryNamespace).UpdateStatus(ctx, job, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.True(t, r.tick(ctx, true))
	saved, err = store.Get(ctx, run.ID)
	require.NoError(t, err)
	assert.True(t, saved.IsTerminal())
	assert.False(t, saved.PendingStartComment)
	assert.Equal(t, 1, backend.commentAttempts)
	assert.Equal(t, []string{run.TicketID}, backend.markedProgress)
}

func TestNormalLaunchRetainsPendingStartComment(t *testing.T) {
	ctx := t.Context()
	store := taskrun.NewMemoryStore()
	client := fake.NewSimpleClientset()
	backend := &recoveringStartComment{mockTicketing: newMockTicketing(nil)}
	start := func() *Reconciler {
		return NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store), WithTicketing(backend),
			WithK8sClient(client), WithNamespace(recoveryNamespace), WithJobBuilder(jobbuilder.NewJobBuilder(recoveryNamespace)),
			WithEngine(&mockEngine{name: "claude-code"}))
	}
	story := ticketing.Ticket{ID: "42", RepoURL: "https://github.com/acme/widgets"}
	require.NoError(t, start().ProcessTicket(ctx, story))
	runs, err := store.ListByTicketID(ctx, story.ID)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.True(t, runs[0].PendingStartComment)

	restarted := start()
	require.True(t, restarted.restoreRunningJobs(ctx))
	restarted.checkRunningJobs(ctx)
	saved, err := store.Get(ctx, runs[0].ID)
	require.NoError(t, err)
	assert.False(t, saved.PendingStartComment)
	assert.Equal(t, 1, backend.commentAttempts)
	assert.Equal(t, []string{story.ID}, backend.markedProgress)
}

type interruptedProgressSaveStore struct {
	*taskrun.MemoryStore
	interrupt bool
}

func (s *interruptedProgressSaveStore) UpdateIfState(ctx context.Context, id string, state taskrun.State, update func(*taskrun.TaskRun) (bool, error)) (*taskrun.TaskRun, error) {
	if s.interrupt {
		return nil, context.Canceled
	}
	return s.MemoryStore.UpdateIfState(ctx, id, state, update)
}

func TestLaunchPersistsTicketProgressBeforeFirstWrite(t *testing.T) {
	for name, gate := range map[string]string{"normal": "", "after approval": "pre_start"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			store := &interruptedProgressSaveStore{MemoryStore: taskrun.NewMemoryStore(), interrupt: true}
			client := fake.NewSimpleClientset()
			backend := &recoveringStartComment{mockTicketing: newMockTicketing(nil)}
			cfg := testConfig()
			if gate != "" {
				cfg.GuardRails.ApprovalGates = []string{gate}
			}
			start := func() *Reconciler {
				return NewReconciler(cfg, testLogger(), WithTaskRunStore(store), WithTicketing(backend),
					WithK8sClient(client), WithNamespace(recoveryNamespace), WithJobBuilder(jobbuilder.NewJobBuilder(recoveryNamespace)),
					WithEngine(&mockEngine{name: "claude-code"}))
			}
			story := ticketing.Ticket{ID: "42", RepoURL: "https://github.com/acme/widgets"}
			r := start()
			require.NoError(t, r.ProcessTicket(ctx, story))
			if gate != "" {
				waiting, ok := r.GetTaskRun(story.ID + "-1")
				require.True(t, ok)
				require.NoError(t, r.ResolveApproval(ctx, waiting.ID, true, "reviewer"))
			}
			runs, err := store.ListByTicketID(ctx, story.ID)
			require.NoError(t, err)
			require.Len(t, runs, 1)
			require.Equal(t, taskrun.StateRunning, runs[0].State)
			assert.True(t, runs[0].PendingMarkInProgress)
			assert.True(t, runs[0].PendingStartComment)

			store.interrupt = false
			restarted := start()
			require.True(t, restarted.restoreRunningJobs(ctx))
			restarted.checkRunningJobs(ctx)
			restarted.checkRunningJobs(ctx)
			saved, err := store.Get(ctx, runs[0].ID)
			require.NoError(t, err)
			assert.False(t, saved.PendingMarkInProgress)
			assert.False(t, saved.PendingStartComment)
			assert.Equal(t, 1, backend.commentAttempts)
		})
	}
}

func TestRecoveryClearsPendingCommentWhenShortcutStoryIsDeleted(t *testing.T) {
	ctx := t.Context()
	store := taskrun.NewMemoryStore()
	run := runningRun("deleted-story", "42", "finished", time.Now())
	run.TicketID, run.State, run.PendingStartComment = "42", taskrun.StateSucceeded, true
	require.NoError(t, store.Save(ctx, run))
	for _, deleted := range []bool{false, true} {
		transport := jobCreateTransport(func(req *http.Request) (*http.Response, error) {
			status, body := http.StatusNotFound, "{}"
			switch req.Method + " " + req.URL.Path {
			case "GET /stories/42/comments":
			case "GET /stories/42":
				if !deleted {
					status, body = http.StatusOK, `{"id":42}`
				}
			default:
				t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		backend := shortcut.NewShortcutBackend("test-token", 0, testLogger(), shortcut.WithBaseURL("http://shortcut.invalid"),
			shortcut.WithHTTPClient(&http.Client{Transport: transport}))
		r := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store), WithTicketing(backend),
			WithK8sClient(fake.NewSimpleClientset()), WithNamespace(recoveryNamespace))
		require.True(t, r.restoreRunningJobs(ctx))
		saved, err := store.Get(ctx, run.ID)
		require.NoError(t, err)
		assert.Equal(t, !deleted, saved.PendingStartComment)
		assert.Equal(t, !deleted, r.recoverClaims.Load())
	}
}

type missingJobReportSaveStore struct {
	*taskrun.MemoryStore
	interrupt bool
}

func (s *missingJobReportSaveStore) Save(ctx context.Context, run *taskrun.TaskRun) error {
	if s.interrupt && !run.PendingMissingJobReport {
		return context.Canceled
	}
	return s.MemoryStore.Save(ctx, run)
}

type missingJobNotifier struct {
	spyNotifier
	err error
}

func (n *missingJobNotifier) UpdateMessage(ctx context.Context, ref, message string) error {
	if n.err != nil {
		return n.err
	}
	return n.spyNotifier.UpdateMessage(ctx, ref, message)
}

func TestMissingJobReportSurvivesRestartWithoutDuplicateComment(t *testing.T) {
	ctx := t.Context()
	store := &missingJobReportSaveStore{MemoryStore: taskrun.NewMemoryStore(), interrupt: true}
	run := runningRun("missing-job", "42", "gone", time.Now())
	run.TicketID, run.State, run.PendingMissingJobReport = "42", taskrun.StateFailed, true
	run.NotificationThreadRef, run.FailureReason = "thread-ref", "job gone"
	require.NoError(t, store.Save(ctx, run))
	var comments []map[string]string
	transport := jobCreateTransport(func(req *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, "{}"
		switch req.Method + " " + req.URL.Path {
		case "PUT /stories/bulk":
		case "GET /member":
			body = `{"id":"osmia"}`
		case "GET /stories/42/comments":
			encoded, err := json.Marshal(comments)
			require.NoError(t, err)
			body = string(encoded)
		case "POST /stories/42/comments":
			var comment map[string]string
			require.NoError(t, json.NewDecoder(req.Body).Decode(&comment))
			comment["author_id"] = "osmia"
			comments = append(comments, comment)
			status = http.StatusCreated
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	backend := shortcut.NewShortcutBackend("test-token", 0, testLogger(), shortcut.WithBaseURL("http://shortcut.invalid"),
		shortcut.WithHTTPClient(&http.Client{Transport: transport}))
	notifier := &missingJobNotifier{err: errors.New("notification unavailable")}
	recover := func() {
		r := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store), WithTicketing(backend),
			WithNotifier(notifier), WithK8sClient(fake.NewSimpleClientset()), WithNamespace(recoveryNamespace))
		require.True(t, r.restoreRunningJobs(ctx))
	}
	recover()
	require.Len(t, comments, 1)

	store.interrupt = false
	recover()
	saved, err := store.Get(ctx, run.ID)
	require.NoError(t, err)
	assert.True(t, saved.PendingMissingJobReport)
	assert.Len(t, comments, 1)

	notifier.err = nil
	store.interrupt = true
	recover()
	assert.Equal(t, []string{"❌ *Osmia failed:* 42"}, notifier.updates)
	store.interrupt = false
	recover()
	saved, err = store.Get(ctx, run.ID)
	require.NoError(t, err)
	assert.False(t, saved.PendingMissingJobReport)
	assert.Len(t, comments, 1)
}

func TestMissingJobReportHandsBackStoryWhenCommentLookupIsForbidden(t *testing.T) {
	for _, forbidden := range []string{"/stories/42/comments", "/member"} {
		t.Run(forbidden, func(t *testing.T) {
			ctx := t.Context()
			store := taskrun.NewMemoryStore()
			run := runningRun("missing-job", "42", "gone", time.Now())
			run.TicketID, run.State, run.PendingMissingJobReport = "42", taskrun.StateFailed, true
			require.NoError(t, store.Save(ctx, run))

			var updates, comments int
			transport := jobCreateTransport(func(req *http.Request) (*http.Response, error) {
				status, body := http.StatusOK, "{}"
				switch req.Method + " " + req.URL.Path {
				case "GET " + forbidden:
					status = http.StatusForbidden
				case "GET /stories/42/comments":
					body = "[]"
				case "PUT /stories/bulk":
					updates++
					if updates == 1 {
						status = http.StatusServiceUnavailable
					}
				case "POST /stories/42/comments":
					comments++
					status = http.StatusCreated
				default:
					t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			backend := shortcut.NewShortcutBackend("test-token", 0, testLogger(), shortcut.WithBaseURL("http://shortcut.invalid"),
				shortcut.WithHTTPClient(&http.Client{Transport: transport}))
			r := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store), WithTicketing(backend),
				WithK8sClient(fake.NewSimpleClientset()), WithNamespace(recoveryNamespace))

			require.True(t, r.restoreRunningJobs(ctx))
			assert.Equal(t, 1, updates)
			assert.Zero(t, comments)
			saved, err := store.Get(ctx, run.ID)
			require.NoError(t, err)
			require.True(t, saved.PendingMissingJobReport)

			require.True(t, r.restoreRunningJobs(ctx))
			saved, err = store.Get(ctx, run.ID)
			require.NoError(t, err)
			assert.False(t, saved.PendingMissingJobReport)
			assert.Equal(t, 2, updates)
			assert.Equal(t, 1, comments)
		})
	}
}

func TestMissingJobReportRetriesNotificationWhenStoryIsDeleted(t *testing.T) {
	ctx := t.Context()
	receiver := newCallbackReceiver(t, http.StatusNoContent)
	store := taskrun.NewMemoryStore()
	run := endedCallbackRun("missing-job", receiver.url(), taskrun.StateFailed)
	run.TicketID, run.NotificationThreadRef = "42", "thread-ref"
	run.PendingMissingJobReport = true
	require.NoError(t, store.Save(ctx, run))
	transport := jobCreateTransport(func(req *http.Request) (*http.Response, error) {
		switch req.Method + " " + req.URL.Path {
		case "GET /stories/42/comments", "PUT /stories/bulk", "GET /stories/42":
			return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
			return nil, nil
		}
	})
	backend := shortcut.NewShortcutBackend("test-token", 0, testLogger(), shortcut.WithBaseURL("http://shortcut.invalid"),
		shortcut.WithHTTPClient(&http.Client{Transport: transport}))
	notifier := &missingJobNotifier{err: errors.New("notification unavailable")}
	r := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store), WithTicketing(backend), WithNotifier(notifier),
		WithK8sClient(fake.NewSimpleClientset()), WithCallbackHandler(testCallbackHandler(callbackSecret)))

	require.True(t, r.restoreRunningJobs(ctx))
	r.runCallbacks(ctx)
	r.waitForCallbacks()
	saved, err := store.Get(ctx, run.ID)
	require.NoError(t, err)
	assert.True(t, saved.PendingMissingJobReport)
	assert.Len(t, receiver.received(), 0)
	assert.True(t, r.recoverClaims.Load(), "a failed notification edit must schedule another recovery pass")

	notifier.err = nil
	require.True(t, r.restoreRunningJobs(ctx))
	r.runCallbacks(ctx)
	r.waitForCallbacks()
	saved, err = store.Get(ctx, run.ID)
	require.NoError(t, err)
	assert.False(t, saved.PendingMissingJobReport)
	assert.Equal(t, []string{"❌ *Osmia failed:* 42"}, notifier.updates)
	require.Len(t, receiver.received(), 1)
	assert.Equal(t, callback.StatusFailed, receiver.onlyCallback().payload.Status)
}

func TestMissingJobReportDeliversCallbackWhenSlackMessageIsGone(t *testing.T) {
	ctx := t.Context()
	receiver := newCallbackReceiver(t, http.StatusNoContent)
	store := taskrun.NewMemoryStore()
	run := endedCallbackRun("missing-job", receiver.url(), taskrun.StateFailed)
	run.PendingMissingJobReport = true
	run.NotificationThreadRef = "1234.5678"
	require.NoError(t, store.Save(ctx, run))
	backend := newMockTicketing(nil)
	var edits int
	transport := jobCreateTransport(func(req *http.Request) (*http.Response, error) {
		assert.Equal(t, "POST /chat.update", req.Method+" "+req.URL.Path)
		edits++
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"ok":false,"error":"message_not_found"}`)),
		}, nil
	})
	notifier := slack.NewSlackChannel("channel", "test-token", testLogger()).
		WithAPIURL("http://slack.invalid").
		WithHTTPClient(&http.Client{Transport: transport})
	r := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store), WithTicketing(backend), WithNotifier(notifier),
		WithK8sClient(fake.NewSimpleClientset()), WithCallbackHandler(testCallbackHandler(callbackSecret)))

	require.True(t, r.restoreRunningJobs(ctx))
	r.runCallbacks(ctx)
	r.waitForCallbacks()

	assert.Equal(t, []string{run.TicketID}, backend.markedFailed)
	assert.Equal(t, 1, edits)
	saved, err := store.Get(ctx, run.ID)
	require.NoError(t, err)
	assert.False(t, saved.PendingMissingJobReport)
	require.Len(t, receiver.received(), 1)
	assert.Equal(t, callback.StatusFailed, receiver.onlyCallback().payload.Status)
}

type progressLockBackend struct {
	*mockTicketing
	checkLock func()
}

func (b *progressLockBackend) MarkRunInProgress(context.Context, string, string) error {
	b.checkLock()
	return nil
}

type approvalLockStore struct {
	*taskrun.MemoryStore
	checkLock func()
}

func (s *approvalLockStore) SaveIfState(ctx context.Context, run *taskrun.TaskRun, state taskrun.State) (bool, error) {
	if run.State == taskrun.StateSucceeded {
		s.checkLock()
	}
	return s.MemoryStore.SaveIfState(ctx, run, state)
}

func TestProgressRetryFinishesBeforeApprovalCompletesStory(t *testing.T) {
	ctx := t.Context()
	store := &approvalLockStore{MemoryStore: taskrun.NewMemoryStore()}
	tr := runningRun("tr-approval", "approval", "job", time.Now())
	require.NoError(t, tr.Transition(taskrun.StateNeedsHuman))
	tr.ApprovalGateType = "pre_merge"
	tr.PendingMarkInProgress = true
	tr.CurrentEngine = "command"
	require.NoError(t, store.Save(ctx, tr))
	backend := &progressLockBackend{mockTicketing: newMockTicketing(nil)}
	cfg := testConfig()
	cfg.MergeRelease.Enabled = true
	r := NewReconciler(cfg, testLogger(), WithTaskRunStore(store), WithTicketing(backend))
	r.taskRuns[tr.IdempotencyKey] = tr

	// Both writes must hold the same mutex. Probe it inside each write
	// so a goroutine scheduling delay cannot hide a missing lock.
	var writes []string
	checkLock := func(write string) {
		writes = append(writes, write)
		if r.ticketProgressMu.TryLock() {
			r.ticketProgressMu.Unlock()
			t.Errorf("%s ran without holding the ticket progress mutex", write)
		}
	}
	backend.checkLock = func() { checkLock("progress update") }
	store.checkLock = func() { checkLock("approval save") }
	r.checkRunningJobs(ctx)
	require.NoError(t, r.ResolveApproval(ctx, tr.ID, true, "reviewer"))
	assert.Equal(t, []string{"progress update", "approval save"}, writes)
	saved, err := store.Get(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, taskrun.StateSucceeded, saved.State)
}

func TestRecoveryQueuesCallbackWhenStandaloneReviewExpires(t *testing.T) {
	ctx := t.Context()
	receiver := newCallbackReceiver(t, http.StatusNoContent)
	store := taskrun.NewMemoryStore()
	run := runningCallbackRun(receiver.url())
	run.UseCase = usecase.NameReview
	run.State = taskrun.StateQueued
	run.Claimed = true
	run.PendingJobName = run.JobName
	run.JobName = ""
	run.JobCreateDeadline = time.Now().Add(time.Hour)
	require.NoError(t, store.Save(ctx, run))
	r := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store), WithK8sClient(fake.NewSimpleClientset()),
		WithCallbackHandler(testCallbackHandler(callbackSecret)))

	require.True(t, r.recoverJobs(ctx))
	r.runCallbacks(ctx)
	r.waitForCallbacks()
	require.Empty(t, receiver.received())
	run.JobCreateDeadline = time.Now().Add(-time.Hour)
	require.NoError(t, store.Save(ctx, run))
	tickAndWait(r)

	require.Len(t, receiver.received(), 1)
	assert.Equal(t, callback.StatusFailed, receiver.onlyCallback().payload.Status)
}

func TestRecoveryKeepsCommentWhenBothProgressWritesFail(t *testing.T) {
	ctx := t.Context()
	store := taskrun.NewMemoryStore()
	run := runningRun("tr-42", "42", "", time.Now())
	run.TicketID, run.PendingJobName = "42", "agent-job"
	run.State, run.Claimed = taskrun.StateQueued, true
	require.NoError(t, store.Save(ctx, run))
	job := agentJob(run.PendingJobName)
	client := fake.NewSimpleClientset(job)
	var attempts, posts int
	transport := jobCreateTransport(func(req *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, "{}"
		switch req.Method + " " + req.URL.Path {
		case "POST /stories/42/labels":
			attempts++
			status = http.StatusServiceUnavailable
		case "GET /stories/42/comments":
			body = "[]"
			if attempts == 0 {
				status = http.StatusServiceUnavailable
			}
		case "GET /member":
			body = `{"id":"osmia"}`
		case "POST /stories/42/comments":
			posts++
		case "PUT /stories/bulk":
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	backend := shortcut.NewShortcutBackend("", 1, testLogger(), shortcut.WithBaseURL("https://shortcut.invalid"),
		shortcut.WithHTTPClient(&http.Client{Transport: transport}))
	r := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store), WithTicketing(backend),
		WithK8sClient(client), WithNamespace(recoveryNamespace))

	require.True(t, r.restoreRunningJobs(ctx))
	saved, err := store.Get(ctx, run.ID)
	require.NoError(t, err)
	assert.True(t, saved.PendingMarkInProgress)
	assert.True(t, saved.PendingStartComment)
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	_, err = client.BatchV1().Jobs(recoveryNamespace).UpdateStatus(ctx, job, metav1.UpdateOptions{})
	require.NoError(t, err)
	r.checkRunningJobs(ctx)

	saved, err = store.Get(ctx, run.ID)
	require.NoError(t, err)
	assert.True(t, saved.IsTerminal())
	assert.False(t, saved.PendingStartComment)
	assert.Equal(t, 1, attempts)
	assert.Equal(t, 2, posts, "the failure and start comments should both be posted")
}
