package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/unitaryai/osmia/internal/metrics"
	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine/command"
	"github.com/unitaryai/osmia/pkg/plugin/scm"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

const (
	reviewLaunchTimeout       = 2 * time.Minute
	reviewCreateRecoveryGrace = 30 * time.Second
)

// processFollowUpTask creates and launches a K8s Job for a review follow-up
// request. Unlike ProcessTicket, it skips ticketing backend calls (no
// MarkInProgress) and sets the review-specific TaskRun fields.
func (r *Reconciler) processFollowUpTask(ctx context.Context, req reviewpoller.FollowUpRequest) bool {
	launched, _ := r.processQueuedFollowUp(ctx, req)
	return launched
}

func (r *Reconciler) processQueuedFollowUp(ctx context.Context, req reviewpoller.FollowUpRequest) (launched, deferred bool) {
	if r.config.Shadow {
		return false, false
	}
	launched, retry, err := r.dispatchReviewFollowUp(ctx, req)
	if errors.Is(err, taskrun.ErrAdmissionBlocked) {
		return false, true
	}
	if !launched && !retry && len(req.Comments) != 0 {
		if recordErr := r.taskRunStore.RecordDeclinedReviewComments(ctx, req.PRURL, req.CommentIDs()); recordErr != nil {
			err = errors.Join(err, recordErr)
			retry = true
		}
	}
	if err != nil {
		r.logger.WarnContext(ctx, "cannot dispatch review follow-up", "pr_url", req.PRURL, "error", err)
	}
	if r.reviewPoller != nil {
		r.reviewPoller.FinishFollowUp(req, retry)
	}
	return launched, false
}

func (r *Reconciler) dispatchReviewFollowUp(ctx context.Context, req reviewpoller.FollowUpRequest) (launched, retry bool, err error) {
	key, eligible, err := r.reviewConcurrencyKey(ctx, req)
	if err != nil || !eligible {
		return false, err != nil, err
	}
	if req.EngineName == "" || r.k8sClient == nil {
		return false, false, fmt.Errorf("review follow-up requires a verified engine and Kubernetes client")
	}
	backend, err := r.scmFor(req.PRURL)
	if err != nil {
		return false, true, err
	}
	status, retry, err := reviewSource(ctx, backend, req)
	if err != nil || status == nil {
		return false, retry, err
	}

	// Keep the original request for the poller's receipt. Only unclaimed feedback
	// goes into this Job and gets acknowledged.
	req.HeadSHA = status.HeadSHA
	req, blocked, err := r.pendingReviewFeedback(ctx, req)
	if err != nil || blocked {
		return false, true, err
	}
	if len(req.Comments) == 0 && req.FailedPipeline == nil {
		return false, false, nil
	}

	tr, job, err := r.buildReviewFollowUp(ctx, req)
	if err != nil {
		return false, false, err
	}
	tr.ConcurrencyKey = key
	tr.JobName = job.Name
	tr.EngineChain = []string{tr.CurrentEngine}
	launchCtx, cancel := context.WithTimeout(ctx, reviewLaunchTimeout)
	defer cancel()
	deadline, _ := launchCtx.Deadline()
	tr.ReviewLaunchDeadline = &deadline

	limit := r.config.ReviewResponse.MaxFollowUpJobs
	if limit <= 0 {
		limit = 3
	}
	claim, err := r.taskRunStore.ClaimReview(ctx, tr, limit, r.maxConcurrentJobs())
	if errors.Is(err, taskrun.ErrReviewActive) || errors.Is(err, taskrun.ErrReviewFeedbackHandled) {
		return false, true, nil
	}
	if err != nil {
		return false, true, err
	}
	if claim.Exhausted != nil {
		// The current limit can be lower than the limit used to claim earlier revisions.
		if !claim.Exhausted.ReviewBudgetExhausted {
			claim.Exhausted.ReviewBudgetExhausted = true
			if err := r.taskRunStore.Save(ctx, claim.Exhausted); err != nil {
				return false, true, err
			}
		}
		r.queueReviewBudgetNotice(claim.Exhausted)
		return false, false, nil
	}

	if err := r.prepareSession(launchCtx, tr.ID); err != nil {
		return false, true, errors.Join(err, r.resolveReviewClaim(ctx, tr, false, true))
	}
	submitting, err := r.taskRunStore.BeginReviewSubmission(launchCtx, tr.ID)
	if err != nil || !submitting {
		return false, true, err
	}
	status, retry, err = reviewSource(launchCtx, backend, req)
	if err != nil || status == nil {
		releaseErr := r.resolveReviewClaim(ctx, tr, false, true)
		return false, retry || releaseErr != nil, errors.Join(err, releaseErr)
	}
	if status.HeadSHA != req.HeadSHA || launchCtx.Err() != nil {
		return false, true, r.resolveReviewClaim(ctx, tr, false, true)
	}

	jobs := r.k8sClient.BatchV1().Jobs(r.namespace)
	if _, err := jobs.Create(launchCtx, job, metav1.CreateOptions{}); err != nil {
		if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) {
			return false, true, errors.Join(err, r.resolveReviewClaim(ctx, tr, false, true))
		}
		exists, lookupErr := r.jobExists(ctx, tr.JobName)
		if !exists {
			// Absence is ambiguous after Create. Keep the claim until recovery
			// can adopt the Job or retire the attempt without spending it again.
			return false, true, errors.Join(err, lookupErr)
		}
	}
	if r.reviewPoller != nil {
		r.reviewPoller.FollowUpLaunched(req.PRURL)
	}
	if err := r.resolveReviewClaim(ctx, tr, true, false); err != nil {
		return true, false, err
	}
	if r.reviewPoller != nil {
		r.reviewPoller.AcknowledgeFollowUp(ctx, backend, req)
	}
	return true, false, nil
}

func (r *Reconciler) reviewConcurrencyKey(ctx context.Context, req reviewpoller.FollowUpRequest) (string, bool, error) {
	if r.config.Concurrency.KeyFrom == nil {
		return "", true, nil
	}
	fetcher, ok := r.ticketing.(ticketing.TicketFetcher)
	if !ok {
		return "", false, fmt.Errorf("ticketing backend cannot fetch the parent story")
	}
	ctx, cancel := context.WithTimeout(ctx, recoveredStatusUpdateTimeout)
	defer cancel()
	parent, err := fetcher.FetchTicket(ctx, req.TicketID)
	if err != nil {
		return "", false, err
	}
	key, eligible := r.concurrencyKey(ctx, parent)
	if eligible {
		return key, true, nil
	}
	message := fmt.Sprintf("Osmia could not process the review follow-up for %s because the %q field is empty. Set the field and request the follow-up again.",
		req.PRURL, r.config.Concurrency.KeyFrom.CustomField)
	return "", false, r.ticketing.AddComment(ctx, req.TicketID, message)
}

func (r *Reconciler) pendingReviewFeedback(ctx context.Context, req reviewpoller.FollowUpRequest) (reviewpoller.FollowUpRequest, bool, error) {
	runs, err := r.taskRunStore.List(ctx)
	if err != nil {
		return req, false, err
	}
	processed := make(map[string]bool)
	for _, tr := range runs {
		if tr.ReviewPRURL != req.PRURL || !tr.CountsAsReviewAttempt() {
			continue
		}
		if !tr.IsTerminal() {
			return req, true, nil
		}
		for _, id := range tr.ReviewFeedbackIDs {
			processed[id] = true
		}
		if req.FailedPipeline != nil && req.FailedPipeline.ID == tr.ReviewPipelineID {
			req.FailedPipeline = nil
		}
	}
	req.Comments = slices.DeleteFunc(slices.Clone(req.Comments), func(c reviewpoller.ClassifiedComment) bool {
		return processed[c.ID]
	})
	return req, false, nil
}

func reviewSource(ctx context.Context, backend scm.Backend, req reviewpoller.FollowUpRequest) (*scm.PullRequest, bool, error) {
	status, err := backend.GetPullRequestStatus(ctx, req.PRURL)
	if err != nil {
		return nil, true, fmt.Errorf("rechecking merge request: %w", err)
	}
	if status.State != "open" {
		return nil, false, nil
	}
	if status.BranchName == "" || status.SourceRepoURL == "" {
		return nil, true, fmt.Errorf("merge request source is unavailable at dispatch")
	}
	if status.BranchName != req.BranchName || repositoryIdentity(status.SourceRepoURL) != repositoryIdentity(req.SourceRepoURL) {
		return nil, false, fmt.Errorf("merge request source changed before dispatch")
	}
	if req.EngineName == command.Name && status.HeadSHA == "" {
		return nil, true, fmt.Errorf("merge request head commit is unavailable at dispatch")
	}
	return status, false, nil
}

func (r *Reconciler) recoverReviewClaims(ctx context.Context) {
	runs, err := r.taskRunStore.List(ctx)
	if err != nil {
		r.logger.WarnContext(ctx, "could not read pending review claims", "error", err)
		return
	}
	for _, tr := range runs {
		if tr.ReviewPRURL == "" || tr.State != taskrun.StateQueued || tr.JobName == "" {
			continue
		}
		if err := r.recoverReviewClaim(ctx, tr); err != nil {
			r.logger.WarnContext(ctx, "could not recover review claim", "task_run_id", tr.ID, "error", err)
		}
	}
}

func (r *Reconciler) recoverReviewClaim(ctx context.Context, tr *taskrun.TaskRun) error {
	tr, err := r.backfillStoredConcurrencyKey(ctx, tr)
	if err != nil && !isPermanentTicketError(err) {
		return err
	}
	if tr.State != taskrun.StateQueued {
		return nil
	}
	exists, err := r.jobExists(ctx, tr.JobName)
	if err != nil {
		return err
	}
	if exists {
		return r.resolveReviewClaim(ctx, tr, true, false)
	}
	if tr.ReviewLaunchDeadline == nil {
		return r.resolveReviewClaim(ctx, tr, false, false)
	}
	// Kubernetes can still finish a submission after the client's deadline.
	if time.Now().Before(tr.ReviewLaunchDeadline.Add(reviewCreateRecoveryGrace)) {
		return nil
	}
	current, err := r.taskRunStore.Get(ctx, tr.ID)
	if err != nil {
		return err
	}
	return r.resolveReviewClaim(ctx, current, false, !current.ReviewSubmissionStarted)
}

func (r *Reconciler) retireMissingReviewJob(ctx context.Context, tr *taskrun.TaskRun) error {
	resolved, err := r.taskRunStore.ResolveReviewClaim(ctx, tr.ID, taskrun.StateRunning, taskrun.StateFailed, false)
	if err != nil {
		return err
	}
	if resolved != nil {
		r.queueReviewBudgetNotice(resolved)
	}
	r.mu.Lock()
	active := r.taskRuns[tr.IdempotencyKey]
	if active != nil && active.State == taskrun.StateRunning {
		if err := active.Transition(taskrun.StateFailed); err != nil {
			r.mu.Unlock()
			return err
		}
		metrics.ActiveJobs.Dec()
	}
	r.mu.Unlock()
	r.cancelStreamReader(tr.ID)
	return nil
}

func (r *Reconciler) resolveReviewClaim(ctx context.Context, tr *taskrun.TaskRun, started, released bool) error {
	state := taskrun.StateFailed
	if started {
		state = taskrun.StateRunning
	}
	resolved, err := r.taskRunStore.ResolveReviewClaim(ctx, tr.ID, taskrun.StateQueued, state, released)
	if err != nil || resolved == nil {
		return err
	}
	r.queueReviewBudgetNotice(resolved)
	if started && r.adoptTaskRun(resolved) {
		metrics.TaskRunsTotal.WithLabelValues(string(taskrun.StateRunning)).Inc()
	}
	return nil
}
