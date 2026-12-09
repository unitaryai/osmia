package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/unitaryai/osmia/internal/callback"
	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/usecase"
	"github.com/unitaryai/osmia/internal/webhook"
	"github.com/unitaryai/osmia/pkg/engine"
)

const reviewSigningSecret = "review-signing-secret"

// reviewEngine stands in for an engine that can run a chosen model. It
// records every spec it is asked to build. It emits no event stream, so the
// test needs no agent pod.
type reviewEngine struct {
	name    string
	tasks   []engine.Task
	configs []engine.EngineConfig
}

func (e *reviewEngine) BuildExecutionSpec(task engine.Task, cfg engine.EngineConfig) (*engine.ExecutionSpec, error) {
	e.tasks = append(e.tasks, task)
	e.configs = append(e.configs, cfg)
	return &engine.ExecutionSpec{Image: "test-image:latest", Command: []string{"review"}, ActiveDeadlineSeconds: 600}, nil
}

func (e *reviewEngine) BuildPrompt(engine.Task) (string, error) { return "review", nil }
func (e *reviewEngine) Name() string                            { return e.name }
func (e *reviewEngine) InterfaceVersion() int                   { return 1 }
func (e *reviewEngine) SupportsModelSelection() bool            { return true }

var _ engine.ModelSelector = (*reviewEngine)(nil)

func reviewTestConfig() *config.Config {
	cfg := testConfig()
	cfg.GuardRails.AllowedRepos = []string{"https://git.example.com/acme/*"}
	cfg.Callbacks = config.CallbacksConfig{
		SigningSecret:     "osmia-callbacks",
		AllowedHosts:      []string{"127.0.0.1"},
		AllowInsecureHTTP: true,
	}
	cfg.ReviewTasks = config.ReviewTasksConfig{
		Enabled:        true,
		SigningSecret:  "osmia-review-tasks",
		AllowedEngines: []string{"claude-code", "codex"},
		AllowedModels:  []string{"example-model"},
	}
	return cfg
}

// reviewHarness is a reconciler serving the review task endpoint, with a
// fake cluster, a ticketing backend that must never be touched, and a
// receiver for callbacks.
type reviewHarness struct {
	t         *testing.T
	r         *Reconciler
	k8s       *fake.Clientset
	engine    *reviewEngine
	ticketing *mockTicketing
	receiver  *callbackReceiver
	server    *webhook.Server
}

func newReviewHarness(t *testing.T, cfg *config.Config, opts ...ReconcilerOption) *reviewHarness {
	t.Helper()
	h := &reviewHarness{
		t:         t,
		k8s:       fake.NewSimpleClientset(),
		engine:    &reviewEngine{name: "claude-code"},
		ticketing: newMockTicketing(nil),
		receiver:  newCallbackReceiver(t, http.StatusOK),
	}
	base := []ReconcilerOption{
		WithK8sClient(h.k8s),
		WithNamespace("test-ns"),
		WithTicketing(h.ticketing),
		WithEngine(h.engine),
		WithEngine(&mockEngine{name: "codex"}),
		WithJobBuilder(&mockJobBuilder{}),
		WithCallbackHandler(testCallbackHandler(callbackSecret)),
	}
	h.r = NewReconciler(cfg, testLogger(), append(base, opts...)...)
	h.r.jobsRecovered.Store(true)

	srv, err := webhook.NewServer(testLogger(), nil, webhook.WithReviewTasks(webhook.ReviewTaskConfig{
		Secret:       []byte(reviewSigningSecret),
		ReplayWindow: 5 * time.Minute,
		Handler:      h.r,
		Canceller:    h.r,
	}))
	require.NoError(t, err)
	h.server = srv
	return h
}

// validReviewFields returns a review task the harness accepts.
func (h *reviewHarness) validReviewFields() map[string]any {
	return map[string]any{
		"request_id":   "req-1",
		"repo_url":     "https://git.example.com/acme/app.git",
		"checkout_ref": "0123456789abcdef0123456789abcdef01234567",
		"title":        "Review the login change",
		"prompt":       "Review this change for security problems.",
		"model":        "example-model",
		"callback_url": h.receiver.url(),
		"labels":       []string{"team:platform"},
	}
}

// submit signs fields as an external system would and posts them to the
// review task endpoint.
func (h *reviewHarness) submit(fields map[string]any) *httptest.ResponseRecorder {
	h.t.Helper()
	body, err := json.Marshal(fields)
	require.NoError(h.t, err)
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	req := httptest.NewRequest(http.MethodPost, webhook.ReviewTasksPath, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(callback.TimestampHeader, timestamp)
	req.Header.Set(callback.SignatureHeader, callback.Sign([]byte(reviewSigningSecret), timestamp, body))
	rec := httptest.NewRecorder()
	h.server.ServeHTTP(rec, req)
	return rec
}

// accepted asserts that rec is a 202 and returns the run it started.
func (h *reviewHarness) accepted(rec *httptest.ResponseRecorder) *taskrun.TaskRun {
	h.t.Helper()
	require.Equal(h.t, http.StatusAccepted, rec.Code, rec.Body.String())
	var resp map[string]string
	require.NoError(h.t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(h.t, "accepted", resp["status"])
	tr, ok := h.r.GetTaskRun(reviewIdempotencyPrefix + "req-1")
	require.True(h.t, ok)
	require.Equal(h.t, tr.ID, resp["task_run_id"])
	return tr
}

// endJob marks the run's Job as ended with the given condition, as
// Kubernetes would.
func (h *reviewHarness) endJob(tr *taskrun.TaskRun, condition batchv1.JobConditionType) {
	h.t.Helper()
	ctx := context.Background()
	job, err := h.k8s.BatchV1().Jobs("test-ns").Get(ctx, tr.JobName, metav1.GetOptions{})
	require.NoError(h.t, err)
	job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{
		Type:    condition,
		Status:  corev1.ConditionTrue,
		Message: "job ended",
	})
	_, err = h.k8s.BatchV1().Jobs("test-ns").UpdateStatus(ctx, job, metav1.UpdateOptions{})
	require.NoError(h.t, err)
}

// TestReviewTaskLaunchesReadOnlyJobAndCallsBack submits a signed review
// task over HTTP, checks the job is launched with the task as asked, then
// ends the job and checks the run calls back without touching the
// ticketing backend.
func TestReviewTaskLaunchesReadOnlyJobAndCallsBack(t *testing.T) {
	h := newReviewHarness(t, reviewTestConfig())

	tr := h.accepted(h.submit(h.validReviewFields()))

	require.Len(t, h.engine.tasks, 1)
	task := h.engine.tasks[0]
	assert.Equal(t, engine.ModeReadOnly, task.ExecutionMode)
	assert.Equal(t, "https://git.example.com/acme/app.git", task.RepoURL)
	assert.Equal(t, "0123456789abcdef0123456789abcdef01234567", task.CheckoutRef)
	assert.Equal(t, h.receiver.url(), task.CallbackURL)
	assert.Equal(t, "Review this change for security problems.", task.Description)
	assert.Equal(t, "Review the login change", task.Title)
	assert.Equal(t, []string{"team:platform"}, task.Labels)
	assert.Equal(t, "req-1", task.TicketID)
	assert.Equal(t, tr.ID, task.TaskRunID)
	assert.Equal(t, "example-model", h.engine.configs[0].Model)

	jobs, err := h.k8s.BatchV1().Jobs("test-ns").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, jobs.Items, 1)
	assert.Equal(t, "job-"+tr.ID, jobs.Items[0].Name)

	assert.Equal(t, taskrun.StateRunning, tr.State)
	assert.Equal(t, usecase.NameReview, tr.UseCase)
	assert.Equal(t, engine.ModeReadOnly, tr.ExecutionMode)
	assert.Equal(t, "example-model", tr.Model)
	assert.Regexp(t, `^tr-review-[0-9a-f]{12}-[0-9]+$`, tr.ID)

	h.r.mu.Lock()
	tr.Result = &engine.TaskResult{Success: true, Summary: "no problems found", RawStructured: json.RawMessage(`{"issues":[]}`)}
	h.r.mu.Unlock()
	h.endJob(tr, batchv1.JobComplete)
	tickAndWait(h.r)

	assert.Equal(t, taskrun.StateSucceeded, tr.State)
	got := h.receiver.onlyCallback()
	assert.Equal(t, "req-1", got.payload.TaskID)
	assert.Equal(t, tr.ID, got.payload.TaskRunID)
	assert.Equal(t, callback.StatusSucceeded, got.payload.Status)
	assert.JSONEq(t, `{"issues":[]}`, string(got.payload.Findings))
	assert.Empty(t, h.ticketing.markedProgress, "a review run has no ticket to mark in progress")
	assert.Empty(t, h.ticketing.markedComplete, "a review run has no ticket to mark complete")
	assert.Empty(t, h.ticketing.markedFailed)
}

// TestReviewTaskFailureCallsBackWithoutTicketing ends a review run's only
// attempt in failure and checks it reports through its callback, not the
// ticketing backend.
func TestReviewTaskFailureCallsBackWithoutTicketing(t *testing.T) {
	h := newReviewHarness(t, reviewTestConfig())
	tr := h.accepted(h.submit(h.validReviewFields()))
	h.r.mu.Lock()
	tr.MaxRetries = 0
	h.r.mu.Unlock()

	h.endJob(tr, batchv1.JobFailed)
	tickAndWait(h.r)

	assert.Equal(t, taskrun.StateFailed, tr.State)
	got := h.receiver.onlyCallback()
	assert.Equal(t, callback.StatusFailed, got.payload.Status)
	assert.Empty(t, h.ticketing.markedFailed, "a review run has no ticket to mark failed")
	assert.Empty(t, h.ticketing.markedComplete)
}

// TestReviewTaskRetryKeepsTask checks that a retry of a review run keeps
// what it was launched with: read_only, the ref, the callback URL, the
// prompt and the model.
func TestReviewTaskRetryKeepsTask(t *testing.T) {
	h := newReviewHarness(t, reviewTestConfig())
	tr := h.accepted(h.submit(h.validReviewFields()))
	require.Equal(t, 1, tr.MaxRetries, "a new run has one retry")

	h.endJob(tr, batchv1.JobFailed)
	tickAndWait(h.r)

	require.Len(t, h.engine.tasks, 2, "the failed attempt must be retried")
	retry := h.engine.tasks[1]
	assert.Equal(t, engine.ModeReadOnly, retry.ExecutionMode)
	assert.Equal(t, "0123456789abcdef0123456789abcdef01234567", retry.CheckoutRef)
	assert.Equal(t, h.receiver.url(), retry.CallbackURL)
	assert.Equal(t, "Review this change for security problems.", retry.Description)
	assert.Equal(t, "example-model", h.engine.configs[1].Model)
	assert.Empty(t, h.receiver.received(), "a retried attempt does not call back")
}

// TestReviewTaskSkipsPostRunTicketGates checks that a review run is not held
// at the pre-merge approval gate, which belongs to the ticket lifecycle, and
// succeeds and calls back straight away.
func TestReviewTaskSkipsPostRunTicketGates(t *testing.T) {
	cfg := reviewTestConfig()
	cfg.GuardRails.ApprovalGates = []string{"pre_merge"}
	h := newReviewHarness(t, cfg)
	tr := h.accepted(h.submit(h.validReviewFields()))

	h.endJob(tr, batchv1.JobComplete)
	tickAndWait(h.r)

	assert.Equal(t, taskrun.StateSucceeded, tr.State)
	assert.Equal(t, callback.StatusSucceeded, h.receiver.onlyCallback().payload.Status)
	assert.Empty(t, h.ticketing.markedComplete)
}
