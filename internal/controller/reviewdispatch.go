package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/unitaryai/osmia/internal/metrics"
	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine/command"
	"github.com/unitaryai/osmia/pkg/plugin/scm"
)

const reviewBudgetNotice = "Osmia has used the automatic revision budget for this merge request. No further automatic revisions will run."

func (r *Reconciler) processFollowUpTask(ctx context.Context, req reviewpoller.FollowUpRequest) bool {
	launched, retry, err := r.dispatchReviewFollowUp(ctx, req)
	if err != nil {
		r.logger.WarnContext(ctx, "cannot dispatch review follow-up", "pr_url", req.PRURL, "error", err)
	}
	if r.reviewPoller != nil {
		r.reviewPoller.FinishFollowUp(req, launched, retry)
	}
	return launched
}

func (r *Reconciler) dispatchReviewFollowUp(ctx context.Context, req reviewpoller.FollowUpRequest) (launched, retry bool, err error) {
	if req.EngineName == "" || r.k8sClient == nil {
		return false, false, fmt.Errorf("review follow-up requires a verified engine and Kubernetes client")
	}
	history, err := r.reviewHistory(ctx, req.PRURL)
	if err != nil {
		return false, true, err
	}
	if history.branch != "" && history.branch != req.BranchName {
		return false, false, fmt.Errorf("merge request source branch differs from its previous follow-up")
	}

	backend, status, retry, err := r.recheckReviewSource(ctx, req)
	if err != nil || status == nil {
		return false, retry, err
	}

	limit := r.reviewRevisionLimit(req.EngineName)
	if history.revisions >= limit || history.exhausted != nil {
		lastRevision := history.exhausted
		if lastRevision == nil {
			lastRevision = history.latestRevision
		}
		lastRevision = r.trackedReviewRun(lastRevision)
		if !lastRevision.ReviewBudgetExhausted {
			lastRevision.ReviewBudgetExhausted = true
			if err := r.taskRunStore.Save(ctx, lastRevision); err != nil {
				lastRevision.ReviewBudgetExhausted = false
				return false, true, err
			}
		}
		r.queueReviewBudgetNotice(lastRevision)
		return false, false, nil
	}
	if r.reviewActive(req.PRURL) {
		return false, true, nil
	}

	req.HeadSHA = status.HeadSHA
	req.Comments = slices.DeleteFunc(slices.Clone(req.Comments), func(c reviewpoller.ClassifiedComment) bool {
		return history.feedbackIDs[c.ID]
	})
	if req.FailedPipeline != nil && history.pipelineIDs[req.FailedPipeline.ID] {
		req.FailedPipeline = nil
	}
	if len(req.Comments) == 0 && req.FailedPipeline == nil {
		return false, false, nil
	}
	tr, job, err := r.buildReviewFollowUp(ctx, req)
	if err != nil {
		return false, false, err
	}
	if err := r.prepareSession(ctx, tr.ID); err != nil {
		return false, true, err
	}

	tr.JobName = job.Name
	tr.ReviewBudgetExhausted = len(req.Comments) > 0 && history.revisions+1 == limit
	tr.EngineChain = []string{tr.CurrentEngine}
	if err := r.taskRunStore.Save(ctx, tr); err != nil {
		return false, true, fmt.Errorf("saving queued review follow-up: %w", err)
	}
	if _, err := r.k8sClient.BatchV1().Jobs(r.namespace).Create(ctx, job, metav1.CreateOptions{}); err != nil {
		return false, true, fmt.Errorf("creating review job: %w", err)
	}
	if err := r.adoptQueuedReview(ctx, tr); err != nil {
		return true, false, err
	}
	if r.reviewPoller != nil {
		r.reviewPoller.AcknowledgeFollowUp(ctx, backend, req)
	}
	return true, false, nil
}

type reviewHistory struct {
	branch         string
	revisions      int
	latestRevision *taskrun.TaskRun
	exhausted      *taskrun.TaskRun
	feedbackIDs    map[string]bool
	pipelineIDs    map[string]bool
}

func (r *Reconciler) reviewHistory(ctx context.Context, prURL string) (reviewHistory, error) {
	var history reviewHistory
	runs, err := r.taskRunStore.List(ctx)
	if err != nil {
		return history, fmt.Errorf("reading review history: %w", err)
	}
	history.feedbackIDs = make(map[string]bool)
	history.pipelineIDs = make(map[string]bool)
	for _, tr := range runs {
		if tr.ReviewPRURL != prURL {
			continue
		}
		if tr.State == taskrun.StateQueued {
			// A recorded Job name can recover a create whose response was lost.
			if tr.JobName == "" {
				continue
			}
			exists, err := r.jobExists(ctx, tr.JobName)
			if err != nil {
				return history, fmt.Errorf("checking previous review launch: %w", err)
			}
			if !exists {
				continue
			}
			if err := r.adoptQueuedReview(ctx, tr); err != nil {
				return history, err
			}
		}
		if tr.PriorBranchName != "" {
			if history.branch != "" && history.branch != tr.PriorBranchName {
				return history, fmt.Errorf("previous review runs disagree on the source branch")
			}
			history.branch = tr.PriorBranchName
		}
		for _, id := range tr.ReviewFeedbackIDs {
			history.feedbackIDs[id] = true
		}
		if tr.ReviewPipelineID != "" {
			history.pipelineIDs[tr.ReviewPipelineID] = true
		}
		if tr.ReviewBudgetExhausted {
			history.exhausted = tr
		}
		if tr.ReviewPipelineID == "" || len(tr.ReviewFeedbackIDs) > 0 {
			history.revisions++
			if last := history.latestRevision; last == nil || tr.CreatedAt.After(last.CreatedAt) ||
				(tr.CreatedAt.Equal(last.CreatedAt) && tr.ID > last.ID) {
				history.latestRevision = tr
			}
		}
	}
	return history, nil
}

func (r *Reconciler) recheckReviewSource(ctx context.Context, req reviewpoller.FollowUpRequest) (scm.Backend, *scm.PullRequest, bool, error) {
	backend, err := r.scmFor(req.PRURL)
	if err != nil {
		return nil, nil, true, err
	}
	status, err := backend.GetPullRequestStatus(ctx, req.PRURL)
	if err != nil {
		return nil, nil, true, fmt.Errorf("rechecking merge request: %w", err)
	}
	if status.State != "open" {
		return nil, nil, false, nil
	}
	if status.BranchName == "" || status.SourceRepoURL == "" {
		return nil, nil, true, fmt.Errorf("merge request source is unavailable at dispatch")
	}
	if status.BranchName != req.BranchName || repositoryIdentity(status.SourceRepoURL) != repositoryIdentity(req.SourceRepoURL) {
		return nil, nil, false, fmt.Errorf("merge request source changed before dispatch")
	}
	if req.EngineName == command.Name && status.HeadSHA == "" {
		return nil, nil, true, fmt.Errorf("merge request head commit is unavailable at dispatch")
	}
	return backend, status, false, nil
}

func (r *Reconciler) reviewActive(prURL string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, tr := range r.taskRuns {
		if tr.ReviewPRURL == prURL && !tr.IsTerminal() {
			return true
		}
	}
	return false
}

func (r *Reconciler) adoptQueuedReview(ctx context.Context, tr *taskrun.TaskRun) error {
	if tracked := r.trackedReviewRun(tr); tracked != tr {
		return r.taskRunStore.Save(ctx, tracked)
	}
	if err := tr.Transition(taskrun.StateRunning); err != nil {
		return err
	}
	err := r.taskRunStore.Save(ctx, tr)
	if r.adoptTaskRun(tr) {
		metrics.ActiveJobs.Inc()
		metrics.TaskRunsTotal.WithLabelValues(string(taskrun.StateRunning)).Inc()
		if r.engineEmitsStream(tr.CurrentEngine) {
			r.startStreamReader(ctx, tr)
		}
	}
	r.queueReviewBudgetNotice(tr)
	return err
}

func (r *Reconciler) reviewRevisionLimit(engineName string) int {
	cfg := r.config.ReviewResponse
	if limit := cfg.MaxFollowUpJobsByEngine[engineName]; limit > 0 {
		return limit
	}
	if cfg.MaxFollowUpJobs > 0 {
		return cfg.MaxFollowUpJobs
	}
	return 3
}

func (r *Reconciler) queueReviewBudgetNotice(tr *taskrun.TaskRun) {
	if tr.ReviewBudgetExhausted && (!tr.ReviewBudgetMRNotified || !tr.ReviewBudgetTicketNotified) {
		r.reviewBudgetNotices[tr.ID] = tr
	}
}

func (r *Reconciler) trackedReviewRun(tr *taskrun.TaskRun) *taskrun.TaskRun {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if tracked := r.taskRuns[tr.IdempotencyKey]; tracked != nil && tracked.ID == tr.ID {
		return tracked
	}
	return tr
}

func (r *Reconciler) retryReviewBudgetNotices(ctx context.Context) {
	for id, queued := range r.reviewBudgetNotices {
		tr := r.trackedReviewRun(queued)
		if err := r.notifyReviewBudget(ctx, tr); err != nil {
			r.logger.WarnContext(ctx, "could not deliver revision budget notice", "task_run_id", id, "error", err)
			continue
		}
		delete(r.reviewBudgetNotices, id)
	}
}

func (r *Reconciler) notifyReviewBudget(ctx context.Context, tr *taskrun.TaskRun) error {
	var mrErr, ticketErr error
	if !tr.ReviewBudgetMRNotified {
		backend, err := r.scmFor(tr.ReviewPRURL)
		if err == nil {
			err = backend.ReplyToComment(ctx, tr.ReviewPRURL, "", "", reviewBudgetNotice)
		}
		if err != nil {
			mrErr = fmt.Errorf("posting merge request revision budget notice: %w", err)
		} else {
			tr.ReviewBudgetMRNotified = true
		}
	}
	if !tr.ReviewBudgetTicketNotified && r.ticketing != nil {
		err := r.ticketing.AddComment(ctx, tr.ParentTicketID, reviewBudgetNotice+"\n\n"+tr.ReviewPRURL)
		if err != nil {
			ticketErr = fmt.Errorf("posting ticket revision budget notice: %w", err)
		} else {
			tr.ReviewBudgetTicketNotified = true
		}
	}
	return errors.Join(mrErr, ticketErr, r.taskRunStore.Save(ctx, tr))
}
