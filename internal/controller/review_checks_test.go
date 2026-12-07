package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/webhook"
	"github.com/unitaryai/osmia/pkg/engine"
)

// TestReviewTaskRejectedByControllerChecks covers the checks that need the
// controller's configuration. Each is answered with 400, and nothing is
// launched.
func TestReviewTaskRejectedByControllerChecks(t *testing.T) {
	tests := []struct {
		name      string
		change    func(map[string]any)
		configure func(*config.Config)
		wantErr   string
	}{
		{
			name:    "repository outside the allowed list",
			change:  func(f map[string]any) { f["repo_url"] = "https://git.example.com/other/app.git" },
			wantErr: `repository "https://git.example.com/other/app.git" not in allowed list`,
		},
		{
			name:    "engine not allowed",
			change:  func(f map[string]any) { f["engine"] = "aider" },
			wantErr: `engine "aider" is not in review_tasks.allowed_engines`,
		},
		{
			name:      "engine allowed but not registered",
			change:    func(f map[string]any) { f["engine"] = "cline" },
			configure: func(c *config.Config) { c.ReviewTasks.AllowedEngines = append(c.ReviewTasks.AllowedEngines, "cline") },
			wantErr:   `engine "cline" is not registered`,
		},
		{
			name:    "model not allowed",
			change:  func(f map[string]any) { f["model"] = "other-model" },
			wantErr: `model "other-model" is not in review_tasks.allowed_models`,
		},
		{
			name:    "engine that cannot choose a model",
			change:  func(f map[string]any) { f["engine"] = "codex" },
			wantErr: `engine "codex" does not support choosing a model`,
		},
		{
			name:    "checkout ref that is not a plain git ref",
			change:  func(f map[string]any) { f["checkout_ref"] = "main; rm -rf /" },
			wantErr: "is not a plain git ref",
		},
		{
			name:    "abbreviated commit ID",
			change:  func(f map[string]any) { f["checkout_ref"] = "0123456789ab" },
			wantErr: "looks like an abbreviated commit ID",
		},
		{
			name:    "callback host not allowed",
			change:  func(f map[string]any) { f["callback_url"] = "https://hooks.example.com/reviews?token=secret-token" },
			wantErr: `callback host "hooks.example.com" is not in callbacks.allowed_hosts`,
		},
		{
			name:    "plugin profile not allowed",
			change:  func(f map[string]any) { f["labels"] = []string{"osmia-plugins:build"} },
			wantErr: `label "osmia-plugins:build" chooses plugin profile "build", which review_tasks.allowed_plugin_profiles does not allow`,
		},
		{
			name: "secret requested in the prompt",
			change: func(f map[string]any) {
				f["prompt"] = "Review this.\n<!-- osmia:secrets\n- ref: k8s://osmia/creds/key\n  env: API_KEY\n-->"
			},
			wantErr: "review tasks cannot request secrets",
		},
		{
			name:    "secret requested in a label",
			change:  func(f map[string]any) { f["labels"] = []string{"osmia:secret:API_KEY=k8s://osmia/creds/key"} },
			wantErr: "review tasks cannot request secrets",
		},
		{
			name:      "http callback without allow_insecure_http",
			configure: func(c *config.Config) { c.Callbacks.AllowInsecureHTTP = false },
			wantErr:   "callback URL must use https",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := reviewTestConfig()
			if tt.configure != nil {
				tt.configure(cfg)
			}
			h := newReviewHarness(t, cfg)
			fields := h.validReviewFields()
			if tt.change != nil {
				tt.change(fields)
			}

			rec := h.submit(fields)

			require.Equal(t, http.StatusBadRequest, rec.Code)
			var resp map[string]string
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Contains(t, resp["error"], tt.wantErr)
			assert.NotContains(t, resp["error"], "secret-token", "the callback URL's query must never be echoed")
			assert.Empty(t, h.engine.tasks, "a refused task must not be launched")
			_, tracked := h.r.GetTaskRun(reviewIdempotencyPrefix + "req-1")
			assert.False(t, tracked)
		})
	}
}

// TestReviewTaskDefaultEngine checks a task that names no engine runs on
// the configured default, and without a model on the engine's own.
func TestReviewTaskDefaultEngine(t *testing.T) {
	cfg := reviewTestConfig()
	cfg.ReviewTasks.DefaultEngine = "claude-code"
	h := newReviewHarness(t, cfg)
	fields := h.validReviewFields()
	delete(fields, "model")

	tr := h.accepted(h.submit(fields))

	assert.Equal(t, "claude-code", tr.Engine)
	require.Len(t, h.engine.configs, 1)
	assert.Empty(t, h.engine.configs[0].Model)
	assert.Empty(t, tr.Model)
}

// TestReviewTaskIdempotency checks that a request ID resubmitted while its
// run is in progress is answered with that run and launches nothing, and
// that once the run has ended the same request ID starts a new run.
func TestReviewTaskIdempotency(t *testing.T) {
	h := newReviewHarness(t, reviewTestConfig())
	first := h.accepted(h.submit(h.validReviewFields()))

	dup := h.submit(h.validReviewFields())

	require.Equal(t, http.StatusOK, dup.Code, dup.Body.String())
	var resp map[string]string
	require.NoError(t, json.Unmarshal(dup.Body.Bytes(), &resp))
	assert.Equal(t, map[string]string{"task_run_id": first.ID, "status": "duplicate"}, resp)
	assert.Len(t, h.engine.tasks, 1, "a duplicate must not launch another job")

	h.r.mu.Lock()
	first.MaxRetries = 0
	h.r.mu.Unlock()
	h.endJob(first, batchv1.JobComplete)
	tickAndWait(h.r)
	require.True(t, first.IsTerminal())

	second := h.accepted(h.submit(h.validReviewFields()))

	assert.NotEqual(t, first.ID, second.ID)
	assert.Len(t, h.engine.tasks, 2, "a resubmission after the run ended must launch a new job")
}

// TestReviewTaskAtCapacity checks that a review task is refused with 429
// and Retry-After, and nothing is launched, when the controller already runs
// as many jobs as guardrails.max_concurrent_jobs allows.
func TestReviewTaskAtCapacity(t *testing.T) {
	cfg := reviewTestConfig()
	cfg.GuardRails.MaxConcurrentJobs = 1
	h := newReviewHarness(t, cfg)
	busy := taskrun.New("tr-busy", "busy", "TICKET-BUSY", "claude-code")
	require.NoError(t, busy.Transition(taskrun.StateRunning))
	h.r.taskRuns[busy.IdempotencyKey] = busy

	rec := h.submit(h.validReviewFields())

	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "60", rec.Header().Get("Retry-After"))
	assert.Empty(t, h.engine.tasks)
}

// TestReviewTaskDuplicateAnsweredAtCapacity checks that a duplicate is
// recognised before the capacity check, since it launches nothing.
func TestReviewTaskDuplicateAnsweredAtCapacity(t *testing.T) {
	cfg := reviewTestConfig()
	cfg.GuardRails.MaxConcurrentJobs = 1
	h := newReviewHarness(t, cfg)
	h.accepted(h.submit(h.validReviewFields()))

	rec := h.submit(h.validReviewFields())

	assert.Equal(t, http.StatusOK, rec.Code)
}

// TestReviewTaskLaunchFailure checks that a review task whose job cannot be
// created is answered with 500 and leaves no tracked run behind.
func TestReviewTaskLaunchFailure(t *testing.T) {
	h := newReviewHarness(t, reviewTestConfig(), WithJobBuilder(&mockJobBuilder{buildErr: assert.AnError}))

	_, err := h.r.SubmitReviewTask(context.Background(), webhook.ReviewTaskRequest{
		RequestID:   "req-1",
		RepoURL:     "https://git.example.com/acme/app.git",
		CheckoutRef: "refs/heads/main",
		Prompt:      "Review.",
		CallbackURL: h.receiver.url(),
	})

	require.Error(t, err)
	assert.NotErrorIs(t, err, webhook.ErrReviewTaskInvalid)
	assert.NotErrorIs(t, err, webhook.ErrReviewTaskAtCapacity)
	_, tracked := h.r.GetTaskRun(reviewIdempotencyPrefix + "req-1")
	assert.False(t, tracked)
}

// TestReviewTaskRunIDIsDNSSafe checks a TaskRun ID built from any request
// ID is a valid Kubernetes label value, with room for the Job name prefix
// and attempt suffixes.
func TestReviewTaskRunIDIsDNSSafe(t *testing.T) {
	for _, requestID := range []string{"req-1", "UPPER.case:id_with-everything", "a"} {
		id := reviewTaskRunID(requestID)

		assert.Regexp(t, `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`, id)
		assert.LessOrEqual(t, len("osmia-"+id+"-fb9"), 63)
	}
}

// TestReviewSecretPromptFixtureParses guards the fixture above: the prompt
// form must parse to a secret request, not fail to parse, so the refusal it
// checks is the one for a requested secret.
func TestReviewSecretPromptFixtureParses(t *testing.T) {
	requests, err := taskSecretRequests(engine.Task{
		Description: "Review this.\n<!-- osmia:secrets\n- ref: k8s://osmia/creds/key\n  env: API_KEY\n-->",
	})

	require.NoError(t, err)
	assert.Len(t, requests, 1)
}
