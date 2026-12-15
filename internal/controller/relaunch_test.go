package controller

import (
	"context"
	"errors"
	"net/http"
	"strings"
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
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/unitaryai/osmia/internal/callback"
	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/metrics"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/usecase"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing/shortcut"
)

func TestRelaunchRecoversJobCreatedBeforeRestart(t *testing.T) {
	for _, tt := range []struct {
		name         string
		fallback     []string
		continuation bool
		suffix       string
	}{
		{name: "retry", suffix: "-r1"},
		{name: "fallback", fallback: []string{"aider"}, suffix: "-fb2"},
		{name: "continuation", continuation: true, suffix: "-c1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()

			cfg := testConfig()
			cfg.Engines.Default = "codex"
			cfg.Engines.FallbackEngines = tt.fallback
			client := fake.NewSimpleClientset()
			jobs := client.BatchV1().Jobs(recoveryNamespace)
			store := &relaunchInterruptStore{MemoryStore: taskrun.NewMemoryStore()}
			backend := newMockTicketing(nil)
			newReconciler := func() *Reconciler {
				return NewReconciler(cfg, testLogger(),
					WithEngine(&mockEngine{name: "codex"}),
					WithEngine(&mockEngine{name: "aider"}),
					WithTaskRunStore(store),
					WithTicketing(backend),
					WithK8sClient(client),
					WithJobBuilder(jobbuilder.NewJobBuilder(recoveryNamespace)),
					WithNamespace(recoveryNamespace),
				)
			}

			first := newReconciler()
			ticket := ticketing.Ticket{ID: "TICKET-1", Title: "Fix a bug", RepoURL: "https://github.com/org/repo"}
			require.NoError(t, first.ProcessTicket(ctx, ticket))
			tr, ok := first.GetTaskRun("TICKET-1-1")
			require.True(t, ok)
			original, err := jobs.Get(ctx, tr.JobName, metav1.GetOptions{})
			require.NoError(t, err)
			store.interruptRunningSave = true
			if tt.continuation {
				require.NoError(t, tr.Transition(taskrun.StateNeedsHuman))
				tr.ApprovalGateType = "continuation"
				require.NoError(t, first.ResolveApproval(ctx, tr.ID, true, "reviewer"))
			} else {
				original.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
				_, err = jobs.UpdateStatus(ctx, original, metav1.UpdateOptions{})
				require.NoError(t, err)
				require.NoError(t, first.reconcileOnce(ctx))
			}
			assert.Equal(t, taskrun.StateRunning, tr.State)
			stored, err := store.Get(ctx, tr.ID)
			require.NoError(t, err)
			require.Equal(t, taskrun.StateRetrying, stored.State)
			replacement, err := jobs.Get(ctx, original.Name+tt.suffix, metav1.GetOptions{})
			require.NoError(t, err)
			replacement.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
			_, err = jobs.UpdateStatus(ctx, replacement, metav1.UpdateOptions{})
			require.NoError(t, err)

			restarted := newReconciler()
			require.True(t, restarted.restoreRunningJobs(ctx))
			require.NoError(t, restarted.reconcileOnce(ctx))

			stored, err = store.Get(ctx, tr.ID)
			require.NoError(t, err)
			assert.Equal(t, taskrun.StateSucceeded, stored.State)
			assert.Equal(t, replacement.Name, stored.JobName)
			assert.Equal(t, []string{ticket.ID}, backend.markedComplete)
			assert.Empty(t, backend.markedFailed)
			allJobs, err := jobs.List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			assert.Len(t, allJobs.Items, 2)
		})
	}
}

type relaunchInterruptStore struct {
	*taskrun.MemoryStore
	interruptRunningSave bool
}

func (s *relaunchInterruptStore) Save(ctx context.Context, tr *taskrun.TaskRun) error {
	if s.interruptRunningSave && tr.State == taskrun.StateRunning {
		s.interruptRunningSave = false
		return context.Canceled
	}
	return s.MemoryStore.Save(ctx, tr)
}

// TestRelaunchClearsPreviousResult checks that each way of starting a new
// Job for a task run drops the result of the attempt it replaces. A kept
// failed result would be read as the new attempt's own when that attempt
// ends without one, and handleJobComplete would then fail a run that may
// have succeeded.
func TestRelaunchClearsPreviousResult(t *testing.T) {
	tests := []struct {
		name   string
		launch func(r *Reconciler, tr *taskrun.TaskRun)
	}{
		{
			name: "retry",
			launch: func(r *Reconciler, tr *taskrun.TaskRun) {
				r.launchRetryJob(context.Background(), tr, "")
			},
		},
		{
			name: "fallback",
			launch: func(r *Reconciler, tr *taskrun.TaskRun) {
				r.launchFallbackJob(context.Background(), tr, "codex")
			},
		},
		{
			name: "continuation",
			launch: func(r *Reconciler, tr *taskrun.TaskRun) {
				r.launchContinuationJob(context.Background(), tr)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := retryingTaskRunWithFailedResult()
			r := relaunchReconciler(tr, fake.NewSimpleClientset())

			tt.launch(r, tr)

			require.NotEmpty(t, tr.JobName, "the new Job was not launched")
			assert.Nil(t, tr.Result)
			assert.Equal(t, priorBranch, tr.PriorBranchName)
			assert.Equal(t, priorMR, tr.PriorMergeRequestURL)
		})
	}
}

func TestLaunchFallbackJobPersistsWithoutHoldingReconcilerLock(t *testing.T) {
	tr := retryingTaskRunWithFailedResult()
	r := relaunchReconciler(tr, fake.NewSimpleClientset())
	store := &saveObserverStore{
		MemoryStore: taskrun.NewMemoryStore(),
		observe: func() {
			require.True(t, r.mu.TryLock(), "store write must leave the reconciler lock available")
			r.mu.Unlock()
		},
	}
	r.taskRunStore = store

	r.launchFallbackJob(context.Background(), tr, "codex")

	launchedJob := tr.JobName
	require.NotEmpty(t, launchedJob)
	tr.JobName = "unsaved-change"

	saved, err := store.Get(context.Background(), tr.ID)
	require.NoError(t, err)
	assert.Equal(t, taskrun.StateRunning, saved.State)
	assert.Equal(t, launchedJob, saved.JobName)
	assert.Nil(t, saved.Result)
}

type saveObserverStore struct {
	*taskrun.MemoryStore
	observe func()
}

func (s *saveObserverStore) Save(ctx context.Context, tr *taskrun.TaskRun) error {
	s.observe()
	return s.MemoryStore.Save(ctx, tr)
}

// TestLaunchRetryJobKeepsResultWhenJobCreateFails checks that the previous
// result survives a launch that never created a Job, since nothing replaced
// that attempt.
func TestLaunchRetryJobKeepsResultWhenJobCreateFails(t *testing.T) {
	k8s := fake.NewSimpleClientset()
	k8s.PrependReactor("create", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("api server unavailable")
	})
	tr := retryingTaskRunWithFailedResult()
	previous := tr.Result
	r := relaunchReconciler(tr, k8s)

	r.launchRetryJob(context.Background(), tr, "")

	assert.Same(t, previous, tr.Result)
}

const (
	priorBranch = "sc-TICKET-1"
	priorMR     = "https://gitlab.com/org/repo/-/merge_requests/7"
)

// TestSecondRetryKeepsPriorWork reproduces review on #111: the first retry
// clears the result, ends without one of its own, and is retried again.
// The second retry must still be told about the branch and merge request
// the first attempt opened, or the agent can open a second request.
func TestSecondRetryKeepsPriorWork(t *testing.T) {
	tr := retryingTaskRunWithFailedResult()
	tr.MaxRetries = 2
	r := relaunchReconciler(tr, fake.NewSimpleClientset())
	eng := &capturingEngine{mockEngine: mockEngine{name: "claude-code"}}
	r.engines["claude-code"] = eng

	r.launchRetryJob(context.Background(), tr, "")
	require.Nil(t, tr.Result)
	// The retry ends without a result and is retried again.
	require.NoError(t, tr.Transition(taskrun.StateFailed))
	require.NoError(t, tr.Transition(taskrun.StateRetrying))
	tr.RetryCount++
	r.launchRetryJob(context.Background(), tr, "")

	assert.Equal(t, priorBranch, eng.lastTask.PriorBranchName)
	assert.Equal(t, priorMR, eng.lastTask.PriorMergeRequestURL)
}

// TestHandleJobFailedFailsRunWhenRetryCannotStart checks that a retry whose
// Job is never created fails the run and its ticket, rather than leaving it
// in Retrying, a state nothing polls.
func TestHandleJobFailedFailsRunWhenRetryCannotStart(t *testing.T) {
	tb := newMockTicketing(nil)
	tr := taskrun.New("tr-1", "key-1", "TICKET-1", "claude-code")
	tr.CurrentEngine = "claude-code"
	// Retries remain after this one, so only marking them spent makes the
	// failed run terminal.
	tr.MaxRetries = 2
	_ = tr.Transition(taskrun.StateRunning)
	k8s := fake.NewSimpleClientset()
	k8s.PrependReactor("create", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(batchv1.Resource("jobs"), "replacement", errors.New("create forbidden"))
	})
	r := relaunchReconciler(tr, k8s)
	r.ticketing = tb

	r.handleJobFailed(context.Background(), tr, "tests did not pass")

	assert.Equal(t, taskrun.StateFailed, tr.State)
	assert.Equal(t, []string{"TICKET-1"}, tb.markedFailed)
	assert.Equal(t, []string{"retry could not be started"}, tb.failReasons)
	assert.True(t, tr.IsTerminal(), "a run whose retry never started must not block new triggers")
}

func TestFailedRunReportsFailureOnlyAfterSave(t *testing.T) {
	for _, tt := range []struct {
		name     string
		retries  int
		fallback []string
	}{
		{name: "terminal failure"},
		{name: "retry cannot start", retries: 1},
		{name: "fallback cannot start", fallback: []string{"claude-code", "codex"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			receiver := newCallbackReceiver(t, http.StatusNoContent)
			tr := runningRun("tr-1", "key-1", "job-1", time.Now())
			tr.CallbackURL = receiver.url()
			tr.CurrentEngine = "claude-code"
			tr.EngineAttempts = []string{tr.CurrentEngine}
			tr.MaxRetries = tt.retries
			job := agentJob(tr.JobName)
			job.Status.Conditions = []batchv1.JobCondition{{
				Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
				Reason: batchv1.JobReasonDeadlineExceeded, Message: "job hit its deadline",
			}}
			client := fake.NewSimpleClientset(job)
			client.PrependReactor("create", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewBadRequest("job rejected")
			})
			store := &failedRunSaveInterrupt{MemoryStore: taskrun.NewMemoryStore()}
			require.NoError(t, store.Save(ctx, tr))
			backend := newMockTicketing(nil)
			r := NewReconciler(testConfig(), testLogger(),
				WithTaskRunStore(store), WithK8sClient(client), WithNamespace(recoveryNamespace), WithTicketing(backend),
				WithEngine(&mockEngine{name: "claude-code"}), WithEngine(&mockEngine{name: "codex"}),
				WithJobBuilder(&mockJobBuilder{}), WithCallbackHandler(testCallbackHandler(callbackSecret)),
			)
			r.trackRun(tr.IdempotencyKey, tr)
			r.engineChains[tr.IdempotencyKey] = tt.fallback

			tickAndWait(r)

			assert.Empty(t, backend.markedFailed, "the failed save must suppress the ticket update")
			require.Empty(t, receiver.received(), "the failed save must suppress the callback")
			persisted, err := store.Get(ctx, tr.ID)
			require.NoError(t, err)
			if persisted.PendingJobName != "" {
				persisted.JobCreateDeadline = time.Now().Add(-jobCreateSettleWindow)
				require.NoError(t, store.Save(ctx, persisted))
			}
			lookupFailed := false
			client.PrependReactor("get", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
				if lookupFailed {
					return false, nil, nil
				}
				lookupFailed = true
				return true, nil, errors.New("api server unavailable")
			})
			restarted := NewReconciler(testConfig(), testLogger(),
				WithTaskRunStore(store), WithK8sClient(client), WithNamespace(recoveryNamespace), WithTicketing(backend),
				WithCallbackHandler(testCallbackHandler(callbackSecret)),
			)
			require.False(t, restarted.tick(ctx, false))
			require.True(t, restarted.tick(ctx, false))
			restarted.waitForCallbacks()
			tickAndWait(restarted)
			require.Equal(t, []string{tr.TicketID}, backend.markedFailed)
			require.Len(t, backend.failReasons, 1)
			result := receiver.onlyCallback().payload
			assert.Equal(t, tr.ID, result.TaskRunID)
			assert.Equal(t, backend.failReasons[0], result.Reason)
			if tt.retries == 0 && len(tt.fallback) == 0 {
				assert.Equal(t, callback.StatusTimedOut, result.Status)
			} else {
				assert.Equal(t, callback.StatusFailed, result.Status)
			}
		})
	}
}

type failedRunSaveInterrupt struct {
	*taskrun.MemoryStore
	interrupted bool
}

func (s *failedRunSaveInterrupt) Save(ctx context.Context, tr *taskrun.TaskRun) error {
	if tr.State == taskrun.StateFailed && !s.interrupted {
		s.interrupted = true
		return errors.New("store unavailable")
	}
	return s.MemoryStore.Save(ctx, tr)
}

// TestHandleJobCompleteSavesPriorMergeRequest checks that a run which
// succeeds without reporting a merge request is saved with the one an
// earlier attempt opened. The review poller reads it from the store after a
// restart.
func TestHandleJobCompleteSavesPriorMergeRequest(t *testing.T) {
	tr := taskrun.New("tr-1", "key-1", "TICKET-1", "claude-code")
	_ = tr.Transition(taskrun.StateRunning)
	tr.PriorBranchName = priorBranch
	tr.PriorMergeRequestURL = priorMR
	store := &mergeRequestSaveRecorder{MemoryStore: taskrun.NewMemoryStore()}
	r := relaunchReconciler(tr, fake.NewSimpleClientset())
	r.taskRunStore = store

	r.handleJobComplete(context.Background(), tr)

	require.Equal(t, taskrun.StateSucceeded, tr.State)
	require.NotEmpty(t, store.savedMRs)
	assert.Equal(t, priorMR, store.savedMRs[0], "the first save after success must hold the merge request")
}

// mergeRequestSaveRecorder records the merge request URL each Save sees, since
// MemoryStore keeps the pointer and later changes would show through.
type mergeRequestSaveRecorder struct {
	*taskrun.MemoryStore
	savedMRs []string
}

func (s *mergeRequestSaveRecorder) Save(ctx context.Context, tr *taskrun.TaskRun) error {
	mr := ""
	if tr.Result != nil {
		mr = tr.Result.MergeRequestURL
	}
	s.savedMRs = append(s.savedMRs, mr)
	return s.MemoryStore.Save(ctx, tr)
}

// TestCompletedResultCarriesPriorWork checks that a run which succeeds
// without reporting a merge request is recorded with the one an earlier
// attempt opened, so the review poller still watches it.
func TestCompletedResultCarriesPriorWork(t *testing.T) {
	tests := []struct {
		name       string
		result     *engine.TaskResult
		wantMR     string
		wantBranch string
	}{
		{name: "no result", result: nil, wantMR: priorMR, wantBranch: priorBranch},
		{name: "result without a merge request", result: &engine.TaskResult{Success: true}, wantMR: priorMR, wantBranch: priorBranch},
		{
			name:   "result with its own merge request",
			result: &engine.TaskResult{Success: true, MergeRequestURL: "https://gitlab.com/org/repo/-/merge_requests/8"},
			wantMR: "https://gitlab.com/org/repo/-/merge_requests/8",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := taskrun.New("tr-1", "key-1", "TICKET-1", "claude-code")
			tr.PriorBranchName = priorBranch
			tr.PriorMergeRequestURL = priorMR
			tr.Result = tt.result

			result := completedResult(tr)

			assert.True(t, result.Success)
			assert.Equal(t, tt.wantMR, result.MergeRequestURL)
			assert.Equal(t, tt.wantBranch, result.BranchName)
		})
	}
}

func retryingTaskRunWithFailedResult() *taskrun.TaskRun {
	tr := taskrun.New("tr-1", "key-1", "TICKET-1", "claude-code")
	tr.CurrentEngine = "claude-code"
	tr.EngineAttempts = []string{"claude-code"}
	_ = tr.Transition(taskrun.StateRunning)
	_ = tr.Transition(taskrun.StateFailed)
	_ = tr.Transition(taskrun.StateRetrying)
	tr.Result = &engine.TaskResult{
		Success:         false,
		Summary:         "tests still fail",
		BranchName:      priorBranch,
		MergeRequestURL: priorMR,
	}
	return tr
}

func relaunchReconciler(tr *taskrun.TaskRun, k8s *fake.Clientset) *Reconciler {
	return &Reconciler{
		config:    testConfig(),
		logger:    testLogger(),
		k8sClient: k8s,
		engines: map[string]engine.ExecutionEngine{
			"claude-code": &mockEngine{name: "claude-code"},
			"codex":       &mockEngine{name: "codex"},
		},
		jobBuilder:    &mockJobBuilder{},
		taskRuns:      map[string]*taskrun.TaskRun{tr.IdempotencyKey: tr},
		ticketCache:   map[string]ticketing.Ticket{tr.TicketID: {ID: tr.TicketID, Title: "Fix something"}},
		taskRunStore:  taskrun.NewMemoryStore(),
		namespace:     "test-ns",
		streamReaders: make(map[string]context.CancelFunc),
	}
}

func TestRelaunchAdoptsJobAfterCreateTimeout(t *testing.T) {
	tests := []struct {
		name   string
		launch func(r *Reconciler, tr *taskrun.TaskRun)
	}{
		{name: "retry", launch: func(r *Reconciler, tr *taskrun.TaskRun) { r.launchRetryJob(context.Background(), tr, "") }},
		{name: "fallback", launch: func(r *Reconciler, tr *taskrun.TaskRun) { r.launchFallbackJob(context.Background(), tr, "codex") }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k8s := fake.NewSimpleClientset()
			k8s.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
				require.NoError(t, k8s.Tracker().Add(action.(k8stesting.CreateAction).GetObject()))
				return true, nil, context.DeadlineExceeded
			})
			tr := retryingTaskRunWithFailedResult()
			r := relaunchReconciler(tr, k8s)

			tt.launch(r, tr)

			jobs, err := k8s.BatchV1().Jobs("test-ns").List(context.Background(), metav1.ListOptions{})
			require.NoError(t, err)
			require.Len(t, jobs.Items, 1)
			assert.Equal(t, jobs.Items[0].Name, tr.JobName)
			assert.Equal(t, taskrun.StateRunning, tr.State)
		})
	}
}

func TestRelaunchUsesTaskRunRepository(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name   string
		launch func(*Reconciler, *taskrun.TaskRun)
	}{
		{"retry", func(r *Reconciler, tr *taskrun.TaskRun) { r.launchRetryJob(ctx, tr, "") }},
		{"continuation", func(r *Reconciler, tr *taskrun.TaskRun) { r.launchContinuationJob(ctx, tr) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tr := retryingTaskRunWithFailedResult()
			tr.RepoURL = "https://gitlab.com/group/original"
			r := relaunchReconciler(tr, fake.NewSimpleClientset())
			r.ticketCache[tr.TicketID] = ticketing.Ticket{ID: tr.TicketID, RepoURL: "https://gitlab.com/group/other"}
			eng := &capturingEngine{mockEngine: mockEngine{name: tr.CurrentEngine}}
			r.engines[tr.CurrentEngine] = eng

			tt.launch(r, tr)

			require.NotEmpty(t, tr.JobName)
			assert.Equal(t, tr.RepoURL, eng.lastTask.RepoURL)
		})
	}
}

const (
	readOnlyRef     = "refs/merge-requests/12/head"
	testCallbackURL = "https://hooks.example.com/results"
)

// TestRelaunchKeepsExecutionMode checks that every path which builds a task
// for an existing run gives the engine the execution mode, checkout ref and
// callback URL the run was launched with. The ticket does not carry them, so a path that
// rebuilt the task from the ticket alone would send a read_only run through
// the clone, branch, push and merge request flow. A run launched without an
// explicit mode must stay without one, so its mode is still inferred.
func TestRelaunchKeepsExecutionMode(t *testing.T) {
	paths := []struct {
		name   string
		run    func() *taskrun.TaskRun
		launch func(r *Reconciler, tr *taskrun.TaskRun)
	}{
		{
			name: "retry",
			run:  retryingTaskRunWithFailedResult,
			launch: func(r *Reconciler, tr *taskrun.TaskRun) {
				r.launchRetryJob(context.Background(), tr, "")
			},
		},
		{
			name: "engine fallback",
			run:  retryingTaskRunWithFailedResult,
			launch: func(r *Reconciler, tr *taskrun.TaskRun) {
				r.launchFallbackJob(context.Background(), tr, "claude-code")
			},
		},
		{
			name: "continuation",
			run:  retryingTaskRunWithFailedResult,
			launch: func(r *Reconciler, tr *taskrun.TaskRun) {
				r.launchContinuationJob(context.Background(), tr)
			},
		},
		{
			name: "pre-start approval",
			run:  heldTaskRun,
			launch: func(r *Reconciler, tr *taskrun.TaskRun) {
				require.NoError(t, r.resolvePreStartApproval(context.Background(), tr))
			},
		},
	}
	executions := []struct {
		name        string
		mode        engine.ExecutionMode
		ref         string
		wantRef     string
		callbackURL string
	}{
		{name: "read_only", mode: engine.ModeReadOnly, ref: readOnlyRef, wantRef: readOnlyRef, callbackURL: testCallbackURL},
		{name: "unset", mode: "", ref: "", wantRef: ""},
	}

	for _, path := range paths {
		for _, execution := range executions {
			t.Run(path.name+"/"+execution.name, func(t *testing.T) {
				tr := path.run()
				tr.ExecutionMode = execution.mode
				tr.CheckoutRef = execution.ref
				tr.CallbackURL = execution.callbackURL
				r := relaunchReconciler(tr, fake.NewSimpleClientset())
				r.ticketing = newMockTicketing(nil)
				eng := &capturingEngine{mockEngine: mockEngine{name: "claude-code"}}
				r.engines["claude-code"] = eng

				path.launch(r, tr)

				require.NotEmpty(t, tr.JobName, "the new Job was not launched")
				assert.Equal(t, execution.mode, eng.lastTask.ExecutionMode)
				assert.Equal(t, execution.wantRef, eng.lastTask.CheckoutRef)
				assert.Equal(t, execution.callbackURL, eng.lastTask.CallbackURL)
				assert.Equal(t, execution.callbackURL, tr.CallbackURL)
				assert.Equal(t, tr.ID, eng.lastTask.TaskRunID)
				assert.Equal(t, tr.TicketID, eng.lastTask.TicketID)
			})
		}
	}
}

// TestRetryAfterRestartKeepsExecutionMode follows a read_only run from its
// first launch, through the task run store, to a retry by a controller that
// has only the stored copy: the mode and ref, and the ticket's title,
// description, repository and labels, must survive both the store and the
// empty ticket cache that a restart leaves behind.
func TestRetryAfterRestartKeepsExecutionMode(t *testing.T) {
	ctx := context.Background()
	store := taskrun.NewMemoryStore()
	first := taskrun.New("tr-1", "key-1", "TICKET-1", "claude-code")
	first.CurrentEngine = "claude-code"
	launcher := relaunchReconciler(first, fake.NewSimpleClientset())
	launcher.taskRunStore = store
	launcher.engineChains = map[string][]string{}

	_, err := launcher.launchTaskRun(ctx, launchSpec{
		TaskRun:        first,
		IdempotencyKey: first.IdempotencyKey,
		EngineName:     "claude-code",
		Engine:         launcher.engines["claude-code"],
		EngineChain:    []string{"claude-code"},
		Task: engine.Task{
			ID:            "TICKET-1",
			TicketID:      "TICKET-1",
			TaskRunID:     first.ID,
			Title:         "Review the change",
			Description:   "Read the merge request and report what it breaks.",
			RepoURL:       "https://github.com/org/repo",
			Labels:        []string{"osmia", "review"},
			ExecutionMode: engine.ModeReadOnly,
			CheckoutRef:   readOnlyRef,
			CallbackURL:   testCallbackURL,
		},
		LogMessage: "job created",
	})
	require.NoError(t, err)

	stored, err := store.Get(ctx, first.ID)
	require.NoError(t, err)
	require.NoError(t, stored.Transition(taskrun.StateFailed))
	require.NoError(t, stored.Transition(taskrun.StateRetrying))
	restarted := relaunchReconciler(stored, fake.NewSimpleClientset())
	restarted.ticketCache = map[string]ticketing.Ticket{}
	eng := &capturingEngine{mockEngine: mockEngine{name: "claude-code"}}
	restarted.engines["claude-code"] = eng

	restarted.launchRetryJob(ctx, stored, "")

	require.NotEmpty(t, stored.JobName, "the retry Job was not launched")
	assert.Equal(t, engine.ModeReadOnly, eng.lastTask.ExecutionMode)
	assert.Equal(t, readOnlyRef, eng.lastTask.CheckoutRef)
	assert.Equal(t, testCallbackURL, eng.lastTask.CallbackURL)
	assert.Equal(t, testCallbackURL, stored.CallbackURL)
	assert.Equal(t, "Review the change", eng.lastTask.Title)
	assert.Equal(t, "Read the merge request and report what it breaks.", eng.lastTask.Description)
	assert.Equal(t, "https://github.com/org/repo", eng.lastTask.RepoURL)
	assert.Equal(t, []string{"osmia", "review"}, eng.lastTask.Labels)
}

// heldTaskRun returns a run held at the pre-start approval gate, before its
// first Job.
func heldTaskRun() *taskrun.TaskRun {
	tr := taskrun.New("tr-1", "key-1", "TICKET-1", "claude-code")
	tr.CurrentEngine = "claude-code"
	tr.EngineAttempts = []string{"claude-code"}
	tr.ApprovalGateType = "pre_start"
	_ = tr.Transition(taskrun.StateNeedsHuman)
	return tr
}

func TestRetryAdoptedAfterCreateTimeoutCountsOneJob(t *testing.T) {
	ctx := t.Context()
	cfg := testConfig()
	cfg.Engines.Default = "codex"
	k8s := fake.NewSimpleClientset()
	k8s.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		job := action.(k8stesting.CreateAction).GetObject().(*batchv1.Job)
		if !strings.HasSuffix(job.Name, "-r1") {
			return false, nil, nil
		}
		require.NoError(t, k8s.Tracker().Add(job))
		return true, nil, context.DeadlineExceeded
	})
	store := taskrun.NewMemoryStore()
	r := NewReconciler(cfg, testLogger(), WithTaskRunStore(store), WithK8sClient(k8s),
		WithNamespace(recoveryNamespace), WithEngine(&mockEngine{name: "codex"}),
		WithJobBuilder(jobbuilder.NewJobBuilder(recoveryNamespace)), WithTicketing(newMockTicketing(nil)))
	baseline := testutil.ToFloat64(metrics.ActiveJobs)
	t.Cleanup(func() { metrics.ActiveJobs.Set(baseline) })
	metrics.ActiveJobs.Set(0)
	ticket := keyedStory("retry", "", time.Now())
	require.NoError(t, r.ProcessTicket(ctx, ticket))
	tr, ok := r.GetTaskRun(ticketIdempotencyKey(ticket.ID))
	require.True(t, ok)
	tr.MaxRetries = 1

	jobs := k8s.BatchV1().Jobs(recoveryNamespace)
	updateJob := func(condition batchv1.JobConditionType) {
		job, err := jobs.Get(ctx, tr.JobName, metav1.GetOptions{})
		require.NoError(t, err)
		job.Status.Conditions = []batchv1.JobCondition{{Type: condition, Status: corev1.ConditionTrue}}
		_, err = jobs.UpdateStatus(ctx, job, metav1.UpdateOptions{})
		require.NoError(t, err)
		require.NoError(t, r.reconcileOnce(ctx))
	}
	updateJob(batchv1.JobFailed)
	require.Equal(t, taskrun.StateRunning, tr.State)
	require.True(t, strings.HasSuffix(tr.JobName, "-r1"))
	assert.Equal(t, float64(1), testutil.ToFloat64(metrics.ActiveJobs))

	updateJob(batchv1.JobComplete)
	require.Equal(t, taskrun.StateSucceeded, tr.State)
	assert.Zero(t, testutil.ToFloat64(metrics.ActiveJobs))
}

func TestTerminalSaveRetryDeliversFailureWithoutRestart(t *testing.T) {
	for _, useCase := range []string{usecase.NameTicketing, usecase.NameReview} {
		t.Run(useCase, func(t *testing.T) {
			receiver := newCallbackReceiver(t, http.StatusNoContent)
			run := runningCallbackRun(receiver.url())
			run.UseCase = useCase
			run.MaxRetries = 0
			store := &terminalSaveFailure{MemoryStore: taskrun.NewMemoryStore(), fail: true}
			backend := newMockTicketing(nil)
			r := callbackReconciler(run, finishedJob(batchv1.JobFailed, "", ""),
				WithTaskRunStore(store), WithTicketing(backend), WithCallbackHandler(testCallbackHandler(callbackSecret)))
			tickAndWait(r)
			require.Equal(t, run.ID, store.id)
			require.Empty(t, backend.markedFailed)
			require.Empty(t, receiver.received())

			tickAndWait(r)
			tickAndWait(r)
			if useCase == usecase.NameTicketing {
				assert.Equal(t, []string{run.TicketID}, backend.markedFailed)
			} else {
				assert.Empty(t, backend.markedFailed)
			}
			require.Len(t, receiver.received(), 1)
			assert.Equal(t, callback.StatusFailed, receiver.onlyCallback().payload.Status)
		})
	}
}

func TestTerminalSaveRetryHandsBackOnlyTheReviewFollowUp(t *testing.T) {
	run := runningCallbackRun("")
	run.TicketID, run.ParentTicketID, run.ReviewPRURL = "42-review-follow-up", "42", releaseRequest
	store := &terminalSaveFailure{MemoryStore: taskrun.NewMemoryStore(), fail: true}
	backend := newMockTicketing(nil)
	r := callbackReconciler(run, finishedJob(batchv1.JobFailed, "", ""),
		WithTaskRunStore(store), WithTicketing(backend))

	tickAndWait(r)
	require.Equal(t, run.ID, store.id)
	require.Empty(t, backend.markedFailed)
	tickAndWait(r)

	assert.Equal(t, []string{run.TicketID}, backend.markedFailed)
}

func TestTerminalSaveRetryDeliversFailureAfterPermanentHandbackError(t *testing.T) {
	for _, tt := range []struct {
		name    string
		backend ticketing.Backend
	}{
		{"forbidden", &missingJobReportBackend{
			mockTicketing: newMockTicketing(nil), err: ticketing.HTTPStatusError(http.StatusForbidden),
		}},
		{"invalid story ID", shortcut.NewShortcutBackend("", 0, testLogger())},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			receiver := newCallbackReceiver(t, http.StatusNoContent)
			run := runningCallbackRun(receiver.url())
			store := &terminalSaveFailure{MemoryStore: taskrun.NewMemoryStore(), fail: true}
			handler := testCallbackHandler(callbackSecret)
			r := callbackReconciler(run, finishedJob(batchv1.JobFailed, "", ""),
				WithTaskRunStore(store), WithTicketing(tt.backend), WithCallbackHandler(handler))
			r.checkRunningJobs(ctx)
			require.Equal(t, run.ID, store.id)
			require.NoError(t, r.retryTerminalSaves(ctx))
			saved, err := store.Get(ctx, run.ID)
			require.NoError(t, err)
			require.True(t, saved.PendingMissingJobReport)

			restarted := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store),
				WithK8sClient(fake.NewSimpleClientset()), WithTicketing(tt.backend), WithCallbackHandler(handler))
			require.True(t, restarted.restoreRunningJobs(ctx))
			restarted.runCallbacks(ctx)
			restarted.waitForCallbacks()
			restarted.runCallbacks(ctx)
			restarted.waitForCallbacks()

			saved, err = store.Get(ctx, run.ID)
			require.NoError(t, err)
			assert.False(t, saved.PendingMissingJobReport)
			assert.False(t, restarted.recoverClaims.Load())
			require.Len(t, receiver.received(), 1)
			assert.Equal(t, callback.StatusFailed, receiver.onlyCallback().payload.Status)
		})
	}
}
