package controller

// SubmitReviewTask is the entry point of the review use case: an external
// system submits a task over HTTP (see internal/webhook/reviewtask.go)
// asking for a read-only review of a repository at a given ref, and gets
// the run's result at a callback URL. There is no ticketing backend: the
// run is never marked in progress, complete or failed on a ticket, sends no
// ticket notification, goes through no approval gate or code-review gate,
// and neither queries nor feeds episodic memory. Its use case has no
// ticket lifecycle (see usecase.Gates.TicketLifecycle), which is what keeps
// handleJobComplete and finishFailedRun away from the ticketing backend.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/unitaryai/osmia/internal/callback"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/usecase"
	"github.com/unitaryai/osmia/internal/webhook"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/claudecode"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

// reviewIdempotencyPrefix namespaces review request IDs among the keys of
// r.taskRuns, so a request ID can never collide with a ticket ID.
const reviewIdempotencyPrefix = "review:"

// reviewTaskRunIDPrefix is the TaskRun ID prefix of review runs.
const reviewTaskRunIDPrefix = "tr-review-"

// var _ webhook.ReviewTaskHandler asserts at compile time that the
// Reconciler can serve the review task endpoint directly.
var _ webhook.ReviewTaskHandler = (*Reconciler)(nil)

// SubmitReviewTask starts a read_only run for a review task, or reports the
// run already working on it.
//
// Idempotency: keyed on the request ID. While an earlier run for the same
// request ID has not ended, it is returned as a duplicate and nothing is
// launched; once it has ended, the same request ID starts a new run,
// mirroring ProcessTicket and ProcessIncidentEvent.
//
// The task is refused, wrapping webhook.ErrReviewTaskInvalid, when its
// engine is not registered or not allowed, its model is not allowed or the
// engine cannot choose one, its repository is outside
// guardrails.allowed_repos, a context repository is outside
// review_tasks.allowed_context_repos, its checkout ref is not a plain git
// ref, or its callback URL is not allowed by the callbacks policy, which
// would leave the result undeliverable. It is refused, wrapping
// webhook.ErrReviewTaskAtCapacity, when the controller is already running
// as many jobs as it may. Submissions are serialised, so two requests can
// neither both pass the capacity check nor both start a run for the same
// request ID.
func (r *Reconciler) SubmitReviewTask(ctx context.Context, req webhook.ReviewTaskRequest) (webhook.ReviewTaskResult, error) {
	if r.config.Shadow {
		return webhook.ReviewTaskResult{}, fmt.Errorf("%w: review tasks are unavailable in shadow mode", webhook.ErrReviewTaskInvalid)
	}

	r.admissionMu.Lock()
	defer r.admissionMu.Unlock()

	idempotencyKey := reviewIdempotencyPrefix + req.RequestID
	if existingID, ok := r.unfinishedRunID(idempotencyKey); ok {
		return webhook.ReviewTaskResult{TaskRunID: existingID, Duplicate: true}, nil
	}

	engineName, eng, err := r.reviewEngine(req.Engine)
	if err != nil {
		return webhook.ReviewTaskResult{}, err
	}
	if err := r.checkReviewModel(engineName, eng, req.Model); err != nil {
		return webhook.ReviewTaskResult{}, err
	}

	task := reviewTask(req)
	if err := r.checkReviewTask(task); err != nil {
		return webhook.ReviewTaskResult{}, err
	}

	// Until the Jobs a previous process left running are re-adopted, the
	// active count can miss them, so the capacity check cannot be trusted.
	if !r.jobsRecovered.Load() {
		return webhook.ReviewTaskResult{}, webhook.ErrReviewTaskNotReady
	}
	if r.activeJobCount() >= r.maxConcurrentJobs() {
		return webhook.ReviewTaskResult{}, webhook.ErrReviewTaskAtCapacity
	}

	tr := r.newLaunchTaskRun(reviewTaskRunID(req.RequestID), idempotencyKey, task.TicketID, engineName, usecase.NameReview)
	tr.Model = req.Model
	if err := r.reserveWebhookRun(ctx, tr); err != nil {
		if errors.Is(err, taskrun.ErrAdmissionBlocked) {
			return webhook.ReviewTaskResult{}, webhook.ErrReviewTaskAtCapacity
		}
		return webhook.ReviewTaskResult{}, err
	}
	defer r.finishAdmission(tr)
	defer r.failUnlaunchedTicketClaim(ctx, tr)
	task.TaskRunID = tr.ID

	engineCfg := r.baseEngineConfig(ctx, engineName)
	r.applyRunSettings(&engineCfg, tr, engineName)

	_, err = r.launchTaskRun(ctx, launchSpec{
		TaskRun:        tr,
		IdempotencyKey: idempotencyKey,
		EngineName:     engineName,
		Engine:         eng,
		EngineChain:    []string{engineName},
		Task:           task,
		EngineConfig:   engineCfg,
		LogMessage:     "review job created",
		LogFields:      []any{"request_id", req.RequestID},
	})
	if err != nil {
		return webhook.ReviewTaskResult{}, fmt.Errorf("launching review task %q: %w", req.RequestID, err)
	}
	return webhook.ReviewTaskResult{TaskRunID: tr.ID}, nil
}

// unfinishedRunID returns the ID of the tracked run for key when it has not
// ended.
func (r *Reconciler) unfinishedRunID(key string) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	existing, ok := r.taskRuns[key]
	if !ok || existing.IsTerminal() {
		return "", false
	}
	return existing.ID, true
}

// reviewEngine resolves the engine a review task runs on: the one it asked
// for, or review_tasks' default. It must be allowed by review_tasks and
// registered with the controller.
func (r *Reconciler) reviewEngine(requested string) (string, engine.ExecutionEngine, error) {
	cfg := r.config.ReviewTasks
	name := requested
	if name == "" {
		name = cfg.EffectiveDefaultEngine()
	}
	if !slices.Contains(cfg.AllowedEngines, name) {
		return "", nil, fmt.Errorf("%w: engine %q is not in review_tasks.allowed_engines", webhook.ErrReviewTaskInvalid, name)
	}
	eng, ok := r.engines[name]
	if !ok {
		return "", nil, fmt.Errorf("%w: engine %q is not registered", webhook.ErrReviewTaskInvalid, name)
	}
	return name, eng, nil
}

// checkReviewModel accepts no model, or one listed in
// review_tasks.allowed_models for an engine that can run it.
func (r *Reconciler) checkReviewModel(engineName string, eng engine.ExecutionEngine, model string) error {
	if model == "" {
		return nil
	}
	if !slices.Contains(r.config.ReviewTasks.AllowedModels, model) {
		return fmt.Errorf("%w: model %q is not in review_tasks.allowed_models", webhook.ErrReviewTaskInvalid, model)
	}
	selector, ok := eng.(engine.ModelSelector)
	if !ok || !selector.SupportsModelSelection() {
		return fmt.Errorf("%w: engine %q does not support choosing a model", webhook.ErrReviewTaskInvalid, engineName)
	}
	return nil
}

// checkReviewTask applies the checks that need the controller's
// configuration to a review task's repository, ref, context repositories
// and callback URL.
func (r *Reconciler) checkReviewTask(task engine.Task) error {
	if s, ok := r.jobBuilder.(ContextReposSupporter); ok && !s.SupportsContextRepos() {
		// The checkout and scan of a review's workspace run in init
		// containers too, and a review must never start unscanned.
		return fmt.Errorf("%w: review tasks are not supported by this deployment's execution backend",
			webhook.ErrReviewTaskInvalid)
	}
	if err := checkReviewTaskRequestsNoSecrets(task); err != nil {
		return err
	}
	if err := r.checkReviewTaskPluginProfiles(task.Labels); err != nil {
		return err
	}
	if err := r.checkReviewContextRepos(task.ContextRepos); err != nil {
		return err
	}
	if err := r.validateGuardRails(ticketing.Ticket{RepoURL: task.RepoURL}); err != nil {
		return fmt.Errorf("%w: %v", webhook.ErrReviewTaskInvalid, err)
	}
	if _, err := task.ResolveExecutionMode(); err != nil {
		return fmt.Errorf("%w: %v", webhook.ErrReviewTaskInvalid, err)
	}
	policy := callback.NewURLPolicy(r.config.Callbacks.AllowedHosts, r.config.Callbacks.AllowInsecureHTTP)
	if err := policy.Check(task.CallbackURL); err != nil {
		// Check's errors name the host at most, never the path or query.
		return fmt.Errorf("%w: %v", webhook.ErrReviewTaskInvalid, err)
	}
	return nil
}

// checkReviewTaskRequestsNoSecrets refuses a review task whose prompt or
// labels carry a task-scoped secret reference (an osmia:secrets block or an
// osmia:secret: label), or one that cannot be parsed. A review agent only
// reads code and needs no secret, and its output goes back to the submitter,
// so honouring such a reference would let anyone holding the submission key
// read every secret the resolver's policy allows. Refusing at submission
// means no review run ever records one, so retries cannot resolve one
// either.
func checkReviewTaskRequestsNoSecrets(task engine.Task) error {
	requests, err := taskSecretRequests(task)
	if err != nil {
		return fmt.Errorf("%w: review tasks cannot request secrets: %v", webhook.ErrReviewTaskInvalid, err)
	}
	if len(requests) > 0 {
		return fmt.Errorf("%w: review tasks cannot request secrets", webhook.ErrReviewTaskInvalid)
	}
	return nil
}

// checkReviewTaskPluginProfiles refuses a label that chooses a Claude Code
// plugin profile not in review_tasks.allowed_plugin_profiles. A profile can
// change the engine image, run an init script and mount plugin read tokens,
// so a review task, whose submitter chooses its labels, only gets the ones
// the operator allowed.
func (r *Reconciler) checkReviewTaskPluginProfiles(labels []string) error {
	for _, label := range labels {
		name, ok := strings.CutPrefix(label, claudecode.PluginProfileLabelPrefix)
		if ok && !slices.Contains(r.config.ReviewTasks.AllowedPluginProfiles, name) {
			return fmt.Errorf("%w: label %q chooses plugin profile %q, which review_tasks.allowed_plugin_profiles does not allow",
				webhook.ErrReviewTaskInvalid, label, name)
		}
	}
	return nil
}

// reviewTask builds the engine.Task for a review task. The request ID
// stands in for a ticket ID: it is what the callback reports as task_id.
func reviewTask(req webhook.ReviewTaskRequest) engine.Task {
	title := req.Title
	if title == "" {
		title = "Review " + req.CheckoutRef
	}
	return engine.Task{
		ID:            req.RequestID,
		TicketID:      req.RequestID,
		Title:         title,
		Description:   req.Prompt,
		RepoURL:       req.RepoURL,
		Labels:        slices.Clone(req.Labels),
		ExecutionMode: engine.ModeReadOnly,
		CheckoutRef:   req.CheckoutRef,
		BaseRef:       req.BaseRef,
		CallbackURL:   req.CallbackURL,
		ContextRepos:  reviewContextRepos(req.ContextRepos),
	}
}

// reviewTaskRunID returns a DNS-1123 TaskRun ID for a review task. The
// request ID's own characters need not be valid in a Kubernetes name, and
// its length is not bounded tightly enough for one, so it is represented by
// a short hash; the nanosecond timestamp separates runs for the same
// request ID.
func reviewTaskRunID(requestID string) string {
	sum := sha256.Sum256([]byte(requestID))
	return fmt.Sprintf("%s%s-%d", reviewTaskRunIDPrefix, hex.EncodeToString(sum[:])[:12], time.Now().UnixNano())
}
