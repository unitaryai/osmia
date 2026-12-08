package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/unitaryai/osmia/internal/callback"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
)

const callbackSecret = "callback-test-secret"

// callbackRequest is one callback a test receiver got.
type callbackRequest struct {
	header  http.Header
	body    []byte
	payload callback.Payload
}

// callbackReceiver stands in for the system a run's result is sent to.
type callbackReceiver struct {
	t        *testing.T
	status   int
	mu       sync.Mutex
	requests []callbackRequest
	server   *httptest.Server
}

func newCallbackReceiver(t *testing.T, status int) *callbackReceiver {
	t.Helper()
	rcv := &callbackReceiver{t: t, status: status}
	rcv.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		var payload callback.Payload
		require.NoError(t, json.Unmarshal(body, &payload))
		rcv.mu.Lock()
		rcv.requests = append(rcv.requests, callbackRequest{header: r.Header.Clone(), body: body, payload: payload})
		rcv.mu.Unlock()
		w.WriteHeader(rcv.status)
	}))
	t.Cleanup(rcv.server.Close)
	return rcv
}

func (rcv *callbackReceiver) url() string {
	return rcv.server.URL + "/results"
}

func (rcv *callbackReceiver) received() []callbackRequest {
	rcv.mu.Lock()
	defer rcv.mu.Unlock()
	return append([]callbackRequest(nil), rcv.requests...)
}

// onlyCallback asserts that exactly one callback arrived, signed with the
// shared secret over the timestamp it carries, and returns it.
func (rcv *callbackReceiver) onlyCallback() callbackRequest {
	rcv.t.Helper()
	got := rcv.received()
	require.Len(rcv.t, got, 1, "the run must call back exactly once")
	timestamp := got[0].header.Get(callback.TimestampHeader)
	require.NotEmpty(rcv.t, timestamp)
	assert.Equal(rcv.t, callback.Sign([]byte(callbackSecret), timestamp, got[0].body),
		got[0].header.Get(callback.SignatureHeader))
	return got[0]
}

func testCallbackHandler(secret string) *callback.Handler {
	return callback.NewHandler(callback.Config{
		Secret:            []byte(secret),
		AllowedHosts:      []string{"127.0.0.1"},
		AllowInsecureHTTP: true,
		Retry:             callback.RetryPolicy{MaxAttempts: 2, InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond},
	}, testLogger())
}

// runningCallbackRun is a run in flight whose task asked for a callback to
// callbackURL. It has no retries left, so its Job's end is the run's end.
func runningCallbackRun(callbackURL string) *taskrun.TaskRun {
	tr := taskrun.New("tr-1", "key-1", "TICKET-1", "claude-code")
	tr.CurrentEngine = "claude-code"
	tr.EngineAttempts = []string{"claude-code"}
	tr.MaxRetries = 0
	tr.JobName = "job-tr-1"
	tr.CallbackURL = callbackURL
	_ = tr.Transition(taskrun.StateRunning)
	return tr
}

// finishedJob is the run's Job as Kubernetes reports it once it has ended.
func finishedJob(conditionType batchv1.JobConditionType, reason, message string) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "job-tr-1", Namespace: "test-ns"},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{{
				Type:    conditionType,
				Status:  corev1.ConditionTrue,
				Reason:  reason,
				Message: message,
			}},
		},
	}
}

func callbackReconciler(tr *taskrun.TaskRun, job *batchv1.Job, opts ...ReconcilerOption) *Reconciler {
	base := []ReconcilerOption{
		WithK8sClient(fake.NewSimpleClientset(job)),
		WithNamespace("test-ns"),
		WithTicketing(newMockTicketing(nil)),
		WithEngine(&mockEngine{name: "claude-code"}),
		WithJobBuilder(&mockJobBuilder{}),
	}
	r := NewReconciler(testConfig(), testLogger(), append(base, opts...)...)
	r.taskRuns[tr.IdempotencyKey] = tr
	return r
}

// tickAndWait runs one reconcile pass and waits for the callbacks it started.
func tickAndWait(r *Reconciler) {
	r.tick(context.Background(), true)
	r.waitForCallbacks()
}

// TestRunCallsBackOnceWhenItEnds drives a run through the reconcile loop to
// each way it can end, and checks it sends one signed callback with the right
// status and findings, and no second one on the next pass.
func TestRunCallsBackOnceWhenItEnds(t *testing.T) {
	tests := []struct {
		name             string
		job              *batchv1.Job
		result           *engine.TaskResult
		wantStatus       callback.Status
		wantReason       string
		wantFindings     string
		wantFindingsErr  string
		wantRunState     taskrun.State
		wantInputTokens  int
		wantOutputTokens int
	}{
		{
			name: "success with findings",
			job:  finishedJob(batchv1.JobComplete, "", ""),
			result: &engine.TaskResult{
				Success:       true,
				Summary:       "found two problems",
				RawStructured: json.RawMessage(`{"items":[{"path":"a.go","line":3},{"path":"b.go","line":9}]}`),
				TokenUsage:    &engine.TokenUsage{InputTokens: 1500, OutputTokens: 220},
			},
			wantStatus:       callback.StatusSucceeded,
			wantFindings:     `{"items":[{"path":"a.go","line":3},{"path":"b.go","line":9}]}`,
			wantRunState:     taskrun.StateSucceeded,
			wantInputTokens:  1500,
			wantOutputTokens: 220,
		},
		{
			name:            "success without findings",
			job:             finishedJob(batchv1.JobComplete, "", ""),
			wantStatus:      callback.StatusSucceeded,
			wantFindingsErr: "the agent produced no structured output",
			wantRunState:    taskrun.StateSucceeded,
		},
		{
			name: "success with invalid findings",
			job:  finishedJob(batchv1.JobComplete, "", ""),
			result: &engine.TaskResult{
				Success:       true,
				RawStructured: json.RawMessage(`{"items":[`),
			},
			wantStatus:      callback.StatusSucceeded,
			wantFindingsErr: "the agent's structured output is not valid JSON",
			wantRunState:    taskrun.StateSucceeded,
		},
		{
			name: "agent-reported failure",
			job:  finishedJob(batchv1.JobComplete, "", ""),
			result: &engine.TaskResult{
				Success:       false,
				Summary:       "could not check out the ref",
				RawStructured: json.RawMessage(`{"items":[]}`),
			},
			wantStatus:   callback.StatusFailed,
			wantReason:   "agent reported failure: could not check out the ref",
			wantFindings: `{"items":[]}`,
			wantRunState: taskrun.StateFailed,
		},
		{
			name:            "job failure",
			job:             finishedJob(batchv1.JobFailed, batchv1.JobReasonBackoffLimitExceeded, "Job has reached the specified backoff limit"),
			wantStatus:      callback.StatusFailed,
			wantReason:      "Job has reached the specified backoff limit",
			wantFindingsErr: "the agent produced no structured output",
			wantRunState:    taskrun.StateFailed,
		},
		{
			name:            "timeout at the active deadline",
			job:             finishedJob(batchv1.JobFailed, batchv1.JobReasonDeadlineExceeded, "Job was active longer than specified deadline"),
			wantStatus:      callback.StatusTimedOut,
			wantReason:      "Job was active longer than specified deadline",
			wantFindingsErr: "the agent produced no structured output",
			wantRunState:    taskrun.StateFailed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rcv := newCallbackReceiver(t, http.StatusNoContent)
			tr := runningCallbackRun(rcv.url())
			tr.Result = tt.result
			r := callbackReconciler(tr, tt.job, WithCallbackHandler(testCallbackHandler(callbackSecret)))

			tickAndWait(r)
			tickAndWait(r)

			got := rcv.onlyCallback().payload
			assert.Equal(t, callback.PayloadVersion, got.Version)
			assert.Equal(t, "TICKET-1", got.TaskID)
			assert.Equal(t, "tr-1", got.TaskRunID)
			assert.Equal(t, tt.wantStatus, got.Status)
			assert.Equal(t, tt.wantReason, got.Reason)
			assert.Equal(t, tt.wantFindingsErr, got.FindingsError)
			if tt.wantFindings != "" {
				assert.JSONEq(t, tt.wantFindings, string(got.Findings))
			} else {
				assert.JSONEq(t, "null", string(got.Findings))
			}
			assert.Equal(t, tt.wantInputTokens, got.Usage.InputTokens)
			assert.Equal(t, tt.wantOutputTokens, got.Usage.OutputTokens)
			assert.False(t, got.EndedAt.IsZero())

			assert.Equal(t, tt.wantRunState, tr.State)
			require.NotNil(t, tr.Callback)
			assert.Equal(t, taskrun.CallbackDelivered, tr.Callback.Outcome)
			assert.Equal(t, string(tt.wantStatus), tr.Callback.Status)

			stored, err := r.taskRunStore.Get(context.Background(), tr.ID)
			require.NoError(t, err)
			require.NotNil(t, stored.Callback)
			assert.Equal(t, taskrun.CallbackDelivered, stored.Callback.Outcome)
		})
	}
}

// TestRetriedAttemptDoesNotCallBack checks that a failed attempt with a retry
// to come is not reported as the run's end.
func TestRetriedAttemptDoesNotCallBack(t *testing.T) {
	rcv := newCallbackReceiver(t, http.StatusNoContent)
	tr := runningCallbackRun(rcv.url())
	tr.MaxRetries = 1
	r := callbackReconciler(tr,
		finishedJob(batchv1.JobFailed, batchv1.JobReasonDeadlineExceeded, "Job was active longer than specified deadline"),
		WithCallbackHandler(testCallbackHandler(callbackSecret)))

	tickAndWait(r)

	assert.Equal(t, taskrun.StateRunning, tr.State, "the retry should be running")
	assert.Empty(t, rcv.received())
	assert.Nil(t, tr.Callback)
	assert.False(t, tr.DeadlineExceeded, "the new attempt has not hit its deadline")
	assert.Equal(t, rcv.url(), tr.CallbackURL)
}

// TestCallbackProblemsAreRecordedWithoutChangingTheRun checks that a
// callback which is refused or not delivered is recorded on the run, and
// leaves the run's own outcome as it was.
func TestCallbackProblemsAreRecordedWithoutChangingTheRun(t *testing.T) {
	tests := []struct {
		name         string
		receiverCode int
		callbackURL  func(rcv *callbackReceiver) string
		opts         []ReconcilerOption
		wantOutcome  taskrun.CallbackOutcome
		wantError    string
		wantRequests int
	}{
		{
			name:         "receiver rejects the callback",
			receiverCode: http.StatusForbidden,
			callbackURL:  (*callbackReceiver).url,
			opts:         []ReconcilerOption{WithCallbackHandler(testCallbackHandler(callbackSecret))},
			wantOutcome:  taskrun.CallbackFailed,
			wantError:    "callback receiver answered 403",
			wantRequests: 1,
		},
		{
			name:         "receiver keeps failing",
			receiverCode: http.StatusInternalServerError,
			callbackURL:  (*callbackReceiver).url,
			opts:         []ReconcilerOption{WithCallbackHandler(testCallbackHandler(callbackSecret))},
			wantOutcome:  taskrun.CallbackFailed,
			wantError:    "attempt 2 of 2: callback receiver answered 500",
			wantRequests: 2,
		},
		{
			name:         "host not allowed",
			receiverCode: http.StatusNoContent,
			callbackURL:  func(*callbackReceiver) string { return "https://hooks.example.com/results" },
			opts:         []ReconcilerOption{WithCallbackHandler(testCallbackHandler(callbackSecret))},
			wantOutcome:  taskrun.CallbackNotSent,
			wantError:    `callback host "hooks.example.com" is not in callbacks.allowed_hosts`,
		},
		{
			name:         "no signing secret",
			receiverCode: http.StatusNoContent,
			callbackURL:  (*callbackReceiver).url,
			opts:         []ReconcilerOption{WithCallbackHandler(testCallbackHandler(""))},
			wantOutcome:  taskrun.CallbackNotSent,
			wantError:    "no callback signing secret is configured",
		},
		{
			name:         "callbacks not configured",
			receiverCode: http.StatusNoContent,
			callbackURL:  (*callbackReceiver).url,
			wantOutcome:  taskrun.CallbackNotSent,
			wantError:    "callbacks are not configured",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rcv := newCallbackReceiver(t, tt.receiverCode)
			tr := runningCallbackRun(tt.callbackURL(rcv))
			r := callbackReconciler(tr, finishedJob(batchv1.JobComplete, "", ""), tt.opts...)

			tickAndWait(r)
			tickAndWait(r)

			assert.Equal(t, taskrun.StateSucceeded, tr.State)
			assert.Len(t, rcv.received(), tt.wantRequests)
			require.NotNil(t, tr.Callback)
			assert.Equal(t, tt.wantOutcome, tr.Callback.Outcome)
			assert.Contains(t, tr.Callback.Error, tt.wantError)
		})
	}
}

func TestRunWithoutCallbackURLDoesNotCallBack(t *testing.T) {
	tr := runningCallbackRun("")
	r := callbackReconciler(tr, finishedJob(batchv1.JobComplete, "", ""),
		WithCallbackHandler(testCallbackHandler(callbackSecret)))

	tickAndWait(r)

	assert.Equal(t, taskrun.StateSucceeded, tr.State)
	assert.Nil(t, tr.Callback)
}

func TestTerminalSaveRetryPreservesCallbackDelivery(t *testing.T) {
	rcv := newCallbackReceiver(t, http.StatusNoContent)
	tr := runningCallbackRun(rcv.url())
	store := &terminalSaveFailure{MemoryStore: taskrun.NewMemoryStore(), fail: true}
	r := callbackReconciler(tr, finishedJob(batchv1.JobComplete, "", ""),
		WithCallbackHandler(testCallbackHandler(callbackSecret)))
	r.taskRunStore = store

	tickAndWait(r)
	require.Equal(t, tr.ID, store.id)
	tickAndWait(r)

	restarted := NewReconciler(testConfig(), testLogger(),
		WithTaskRunStore(store), WithCallbackHandler(testCallbackHandler(callbackSecret)))
	restarted.resumeRunCallbacks(t.Context())
	restarted.waitForCallbacks()
	assert.Equal(t, 1, len(rcv.received()))
}

// TestResumeRunCallbacks checks what a restarted controller does with stored
// runs: it sends a callback that was taken on but never finished, or never
// taken on, and leaves finished ones and runs still going alone.
func TestResumeRunCallbacks(t *testing.T) {
	rcv := newCallbackReceiver(t, http.StatusNoContent)
	store := taskrun.NewMemoryStore()
	ctx := context.Background()

	interrupted := endedCallbackRun("tr-interrupted", rcv.url(), taskrun.StateSucceeded)
	interrupted.Callback = &taskrun.CallbackDelivery{Status: "succeeded", Outcome: taskrun.CallbackPending}
	neverTaken := endedCallbackRun("tr-never-taken", rcv.url(), taskrun.StateFailed)
	delivered := endedCallbackRun("tr-delivered", rcv.url(), taskrun.StateSucceeded)
	delivered.Callback = &taskrun.CallbackDelivery{Status: "succeeded", Outcome: taskrun.CallbackDelivered}
	running := taskrun.New("tr-running", "key-running", "TICKET-2", "claude-code")
	running.CallbackURL = rcv.url()
	_ = running.Transition(taskrun.StateRunning)
	for _, tr := range []*taskrun.TaskRun{interrupted, neverTaken, delivered, running} {
		require.NoError(t, store.Save(ctx, tr))
	}
	r := NewReconciler(testConfig(), testLogger(),
		WithTaskRunStore(store),
		WithCallbackHandler(testCallbackHandler(callbackSecret)))

	r.resumeRunCallbacks(ctx)
	r.waitForCallbacks()
	r.resumeRunCallbacks(ctx)
	r.waitForCallbacks()

	sent := map[string]callback.Status{}
	for _, req := range rcv.received() {
		sent[req.payload.TaskRunID] = req.payload.Status
	}
	assert.Equal(t, map[string]callback.Status{
		"tr-interrupted": callback.StatusSucceeded,
		"tr-never-taken": callback.StatusFailed,
	}, sent)
	assert.Len(t, rcv.received(), 2)
	for _, run := range []*taskrun.TaskRun{interrupted, neverTaken} {
		stored, err := store.Get(ctx, run.ID)
		require.NoError(t, err)
		require.NotNil(t, stored.Callback)
		assert.Equal(t, taskrun.CallbackDelivered, stored.Callback.Outcome)
	}
	stored, err := store.Get(ctx, running.ID)
	require.NoError(t, err)
	assert.Nil(t, stored.Callback)
}

func endedCallbackRun(id, callbackURL string, state taskrun.State) *taskrun.TaskRun {
	tr := taskrun.New(id, "key-"+id, "TICKET-1", "claude-code")
	tr.CallbackURL = callbackURL
	tr.State = state
	tr.RetryCount = tr.MaxRetries
	return tr
}

// TestShutdownLeavesCallbackPending checks that a delivery cut short by the
// controller's context ending, whether cancelled or past a deadline, is left
// for the next process to send, while one that fails on a live context is
// recorded as failed.
func TestShutdownLeavesCallbackPending(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want taskrun.CallbackOutcome
	}{
		{name: "cancelled", ctx: cancelled, err: fmt.Errorf("sending callback: %w", context.Canceled), want: taskrun.CallbackPending},
		{name: "deadline", ctx: expired, err: fmt.Errorf("sending callback: %w", context.DeadlineExceeded), want: taskrun.CallbackPending},
		{name: "request timeout on a live context", ctx: context.Background(), err: fmt.Errorf("attempt 5 of 5: %w", context.DeadlineExceeded), want: taskrun.CallbackFailed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := endedCallbackRun("tr-1", "https://hooks.example.com/results", taskrun.StateSucceeded)
			tr.Callback = &taskrun.CallbackDelivery{Status: "succeeded", Outcome: taskrun.CallbackPending}
			r := NewReconciler(testConfig(), testLogger())
			claim := callbackClaim{run: tr, snapshot: *tr, status: callback.StatusSucceeded}

			r.recordCallbackOutcome(tt.ctx, claim, tt.err)

			assert.Equal(t, tt.want, tr.Callback.Outcome)
		})
	}
}

// slowShutdownHandler is a callback handler that holds each delivery until
// its context ends and then takes a moment more to return, as a real request
// does while it is torn down.
type slowShutdownHandler struct {
	started  chan struct{}
	finished atomic.Bool
}

func (h *slowShutdownHandler) OnSuccess(ctx context.Context, _ *taskrun.TaskRun, _ *engine.TaskResult) error {
	return h.wait(ctx)
}

func (h *slowShutdownHandler) OnFailure(ctx context.Context, _ *taskrun.TaskRun, _ string) error {
	return h.wait(ctx)
}

func (h *slowShutdownHandler) wait(ctx context.Context) error {
	close(h.started)
	<-ctx.Done()
	time.Sleep(50 * time.Millisecond)
	h.finished.Store(true)
	return ctx.Err()
}

// TestRunWaitsForCallbacksBeforeReturning checks that Run, once stopped, does
// not return while a callback delivery it started is still finishing, so the
// delivery can record its outcome before the process exits.
func TestRunWaitsForCallbacksBeforeReturning(t *testing.T) {
	store := taskrun.NewMemoryStore()
	require.NoError(t, store.Save(context.Background(),
		endedCallbackRun("tr-1", "https://hooks.example.com/results", taskrun.StateSucceeded)))
	handler := &slowShutdownHandler{started: make(chan struct{})}
	r := NewReconciler(testConfig(), testLogger(),
		WithTaskRunStore(store),
		WithCallbackHandler(handler))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = r.Run(ctx, time.Hour)
		close(done)
	}()
	<-handler.started

	cancel()
	<-done

	assert.True(t, handler.finished.Load(), "Run returned before the callback delivery finished")
}

type callbackDeadlineStore struct {
	*taskrun.MemoryStore
	check func(context.Context)
}

func (s callbackDeadlineStore) Save(ctx context.Context, tr *taskrun.TaskRun) error {
	if tr.Callback != nil && tr.Callback.Outcome == taskrun.CallbackDelivered {
		s.check(ctx)
	}
	return s.MemoryStore.Save(ctx, tr)
}

func TestCallbackOutcomeSaveHasDeadline(t *testing.T) {
	rcv := newCallbackReceiver(t, http.StatusNoContent)
	tr := runningCallbackRun(rcv.url())
	r := callbackReconciler(tr, finishedJob(batchv1.JobComplete, "", ""),
		WithCallbackHandler(testCallbackHandler(callbackSecret)))
	var deadline time.Time
	r.taskRunStore = callbackDeadlineStore{MemoryStore: taskrun.NewMemoryStore(), check: func(ctx context.Context) {
		deadline, _ = ctx.Deadline()
	}}

	tickAndWait(r)

	rcv.onlyCallback()
	require.False(t, deadline.IsZero(), "the outcome save must have a deadline")
	assert.WithinDuration(t, time.Now(), deadline, 10*time.Second)
}

func TestCallbackOutcomeSaveDeadlineStartsAfterLock(t *testing.T) {
	tr := runningCallbackRun("")
	r := callbackReconciler(tr, finishedJob(batchv1.JobComplete, "", ""))
	var deadline time.Time
	r.taskRunStore = callbackDeadlineStore{MemoryStore: taskrun.NewMemoryStore(), check: func(ctx context.Context) {
		deadline, _ = ctx.Deadline()
	}}
	r.terminalMu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.recordCallbackOutcome(t.Context(), callbackClaim{run: tr, snapshot: *tr}, nil)
	}()
	recorded := assert.Eventually(t, func() bool {
		r.mu.RLock()
		defer r.mu.RUnlock()
		return tr.Callback != nil
	}, time.Second, time.Millisecond)
	time.Sleep(25 * time.Millisecond)
	unlockedAt := time.Now()
	r.terminalMu.Unlock()
	<-done

	require.True(t, recorded)
	assert.False(t, deadline.Before(unlockedAt.Add(5*time.Second)), "the save must get five seconds after waiting for the lock")
}
