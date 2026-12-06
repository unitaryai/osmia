package controller

import (
	"context"
	"errors"
	"time"

	"github.com/unitaryai/osmia/internal/taskrun"
)

const reviewBudgetNotice = "Osmia has used the automatic revision budget for this merge request. No further automatic revisions will run."

func (r *Reconciler) queueReviewBudgetNotice(tr *taskrun.TaskRun) {
	if tr.ReviewBudgetExhausted && !tr.ReviewClaimReleased && tr.State != taskrun.StateQueued {
		r.mu.Lock()
		r.reviewBudgetNotices[tr.ID] = tr
		r.mu.Unlock()
	}
}

func (r *Reconciler) retryReviewBudgetNotices(ctx context.Context) {
	r.mu.Lock()
	pending := r.reviewBudgetNotices
	r.reviewBudgetNotices = make(map[string]*taskrun.TaskRun)
	r.mu.Unlock()
	for id, tr := range pending {
		if err := r.notifyReviewBudget(ctx, tr); err != nil {
			r.logger.WarnContext(ctx, "could not deliver revision budget notice", "task_run_id", id, "error", err)
			r.queueReviewBudgetNotice(tr)
		}
	}
}

func (r *Reconciler) notifyReviewBudget(ctx context.Context, tr *taskrun.TaskRun) error {
	postMR := func(ctx context.Context) error {
		backend, err := r.scmFor(tr.ReviewPRURL)
		if err != nil {
			return err
		}
		return backend.ReplyToComment(ctx, tr.ReviewPRURL, "", "", reviewBudgetNotice)
	}
	mrCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	mrErr := r.taskRunStore.DeliverReviewNotice(mrCtx, tr.ReviewPRURL, "merge_request", tr.ReviewBudgetMRNotified, postMR)
	cancel()

	if r.ticketing == nil {
		return mrErr
	}
	postTicket := func(ctx context.Context) error {
		return r.ticketing.AddComment(ctx, tr.ParentTicketID, reviewBudgetNotice+"\n\n"+tr.ReviewPRURL)
	}
	ticketCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return errors.Join(mrErr, r.taskRunStore.DeliverReviewNotice(ticketCtx, tr.ReviewPRURL, "ticket", tr.ReviewBudgetTicketNotified, postTicket))
}
