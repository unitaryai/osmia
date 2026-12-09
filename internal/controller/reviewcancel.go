package controller

// CancelReviewTask lets the submitter of a review task stop its run once it
// no longer needs the result, for example because a newer push superseded
// the commit under review, so the run costs nothing more. See
// internal/webhook/reviewtask_cancel.go for the endpoint.

import (
	"context"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/unitaryai/osmia/internal/callback"
	"github.com/unitaryai/osmia/internal/metrics"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/webhook"
)

// reviewCancelledReason is the failure reason recorded on a cancelled run.
const reviewCancelledReason = "cancelled by the review task's submitter"

// errNoKubernetesClient reports that a Job cannot be deleted because the
// controller has no Kubernetes client.
var errNoKubernetesClient = errors.New("no Kubernetes client is configured")

// var _ webhook.ReviewTaskCanceller asserts at compile time that the
// Reconciler can serve review task cancellation directly.
var _ webhook.ReviewTaskCanceller = (*Reconciler)(nil)

// CancelReviewTask stops the run in progress for the review task with the
// given request ID: it deletes the run's Job, and with it the Job's pods,
// and ends the run as Failed and cancelled, with no further attempt and no
// callback.
//
// Cancelling is idempotent. A request ID with no run in progress, because
// its run ended or it was never submitted, is reported as not running; a
// run an earlier cancel stopped is reported as already cancelled.
//
// It answers webhook.ErrReviewTaskNotReady until the Jobs a previous
// process left running are re-adopted, since until then a running task can
// look unknown, and webhook.ErrReviewTaskBusy while the run is moving
// between attempts. Cancels are serialised with submissions, so a run
// cannot be launched for the request ID while it is being cancelled.
func (r *Reconciler) CancelReviewTask(ctx context.Context, requestID string) (webhook.ReviewTaskCancelResult, error) {
	r.admissionMu.Lock()
	defer r.admissionMu.Unlock()

	if !r.jobsRecovered.Load() {
		return webhook.ReviewTaskCancelResult{}, webhook.ErrReviewTaskNotReady
	}

	tr, outcome := r.reviewRunToCancel(requestID)
	if outcome == webhook.ReviewTaskCancelled {
		if err := r.cancelRun(ctx, tr); err != nil {
			return webhook.ReviewTaskCancelResult{}, fmt.Errorf("cancelling review task %q: %w", requestID, err)
		}
	}

	metrics.ReviewTaskCancellationsTotal.WithLabelValues(string(outcome)).Inc()
	result := webhook.ReviewTaskCancelResult{Outcome: outcome}
	if tr != nil {
		result.TaskRunID = tr.ID
	}
	return result, nil
}

// reviewRunToCancel returns the tracked run for a review task's request ID
// and what cancelling it would do: stop it, nothing because an earlier
// cancel did, or nothing because no run is in progress, in which case the
// run is nil.
func (r *Reconciler) reviewRunToCancel(requestID string) (*taskrun.TaskRun, webhook.ReviewTaskCancelOutcome) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	tr, ok := r.taskRuns[reviewIdempotencyPrefix+requestID]
	switch {
	case !ok:
		return nil, webhook.ReviewTaskNotRunning
	case tr.Cancelled:
		return tr, webhook.ReviewTaskAlreadyCancelled
	case tr.IsTerminal():
		return nil, webhook.ReviewTaskNotRunning
	default:
		return tr, webhook.ReviewTaskCancelled
	}
}

// cancelRun deletes the Job of a running attempt and ends its run as
// cancelled. It holds the attempt for the whole time, so the Job's
// completion or failure cannot be handled, and no retry launched, while
// the run is being cancelled. When the Job cannot be deleted the run is
// left as it was, so the cancel can be tried again.
func (r *Reconciler) cancelRun(ctx context.Context, tr *taskrun.TaskRun) error {
	jobName, err := r.claimRunningAttempt(tr)
	if err != nil {
		return err
	}
	defer r.releaseJobAttempt(tr.ID)

	if err := r.deleteAttemptJob(ctx, jobName); err != nil {
		return err
	}
	if err := r.markRunCancelled(tr); err != nil {
		return err
	}
	r.finishCancelledRun(ctx, tr)

	r.logger.InfoContext(ctx, "review task cancelled",
		"request_id", tr.TicketID,
		"task_run_id", tr.ID,
		"job", jobName,
	)
	return nil
}

// claimRunningAttempt claims the current attempt of a running run and
// returns its Job's name. It returns webhook.ErrReviewTaskBusy when the run
// is not running a confirmed Job, or another goroutine holds the attempt.
func (r *Reconciler) claimRunningAttempt(tr *taskrun.TaskRun) (string, error) {
	r.mu.RLock()
	jobName, state, pendingJobName := tr.JobName, tr.State, tr.PendingJobName
	r.mu.RUnlock()

	if state != taskrun.StateRunning || jobName == "" || pendingJobName != "" {
		return "", webhook.ErrReviewTaskBusy
	}
	if !r.claimJobAttempt(tr, jobName, state) {
		return "", webhook.ErrReviewTaskBusy
	}
	return jobName, nil
}

// deleteAttemptJob deletes a run's Job in the foreground, so Kubernetes
// removes its pods with it. A Job that no longer exists counts as deleted.
func (r *Reconciler) deleteAttemptJob(ctx context.Context, jobName string) error {
	if r.k8sClient == nil {
		return fmt.Errorf("deleting job %q: %w", jobName, errNoKubernetesClient)
	}
	propagation := metav1.DeletePropagationForeground
	err := r.k8sClient.BatchV1().Jobs(r.namespace).Delete(ctx, jobName, metav1.DeleteOptions{
		PropagationPolicy: &propagation,
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting job %q: %w", jobName, err)
	}
	return nil
}

// markRunCancelled ends a running run as Failed and cancelled, with its
// retries spent. Its callback is recorded as not sent, with the cancelled
// status, so no process ever claims it, before or after a restart.
func (r *Reconciler) markRunCancelled(tr *taskrun.TaskRun) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if err := tr.Transition(taskrun.StateFailed); err != nil {
		return err
	}
	tr.Cancelled = true
	tr.RetryCount = tr.MaxRetries
	tr.FailureReason = reviewCancelledReason
	tr.Callback = &taskrun.CallbackDelivery{
		Status:    string(callback.StatusCancelled),
		Outcome:   taskrun.CallbackNotSent,
		Error:     reviewCancelledReason,
		UpdatedAt: time.Now(),
	}
	return nil
}

// finishCancelledRun releases what the controller holds for a cancelled
// run's attempt and saves the run. A failed save is retried by the
// reconcile loop, like that of any run that has ended.
func (r *Reconciler) finishCancelledRun(ctx context.Context, tr *taskrun.TaskRun) {
	defer r.cleanupHeartbeat(tr.ID)
	r.cancelStreamReader(tr.ID)
	r.cleanupPRMEvaluator(tr.ID)
	r.cleanupPodName(tr.ID)

	if tracked, _ := r.GetTaskRun(tr.IdempotencyKey); tracked == tr {
		metrics.ActiveJobs.Dec()
	}
	_ = r.saveTerminalRun(ctx, tr)
}
