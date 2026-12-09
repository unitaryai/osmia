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

// jobDeleteTimeout bounds the request deleting a cancelled run's Job.
// Cancels hold admissionMu, so a stalled API server must not hold up
// submissions for long.
const jobDeleteTimeout = 10 * time.Second

// errNoKubernetesClient reports that a Job cannot be deleted because the
// controller has no Kubernetes client.
var errNoKubernetesClient = errors.New("no Kubernetes client is configured")

// var _ webhook.ReviewTaskCanceller asserts at compile time that the
// Reconciler can serve review task cancellation directly.
var _ webhook.ReviewTaskCanceller = (*Reconciler)(nil)

// CancelReviewTask stops the run in progress for a review task: it records
// the cancellation, deletes the run's Job, and with it the Job's pods, and
// ends the run as Failed and cancelled, with no further attempt and no
// callback. It reports success only once the ended run is stored, so a
// restarted controller never sends the run's callback either.
//
// Cancelling is idempotent. A request ID with no run in progress, because
// its run ended or it was never submitted, is reported as not running, as
// is a run other than the one the request names by task run ID; a run an
// earlier cancel stopped is reported as already cancelled. A cancel that
// failed part way can be sent again to finish it.
//
// It answers webhook.ErrReviewTaskNotReady until the Jobs a previous
// process left running are re-adopted, since until then a running task can
// look unknown, and webhook.ErrReviewTaskBusy while the run is moving
// between attempts. Cancels are serialised with submissions, so a run
// cannot be launched for the request ID while it is being cancelled.
func (r *Reconciler) CancelReviewTask(ctx context.Context, req webhook.ReviewTaskCancelRequest) (webhook.ReviewTaskCancelResult, error) {
	r.admissionMu.Lock()
	defer r.admissionMu.Unlock()

	if !r.jobsRecovered.Load() {
		return webhook.ReviewTaskCancelResult{}, webhook.ErrReviewTaskNotReady
	}

	tr, outcome := r.reviewRunToCancel(req)
	var err error
	switch outcome {
	case webhook.ReviewTaskCancelled:
		err = r.cancelRun(ctx, tr)
	case webhook.ReviewTaskAlreadyCancelled:
		err = r.retryUnsavedCancel(ctx, tr)
	}
	if err != nil {
		return webhook.ReviewTaskCancelResult{}, fmt.Errorf("cancelling review task %q: %w", req.RequestID, err)
	}

	metrics.ReviewTaskCancellationsTotal.WithLabelValues(string(outcome)).Inc()
	result := webhook.ReviewTaskCancelResult{Outcome: outcome}
	if tr != nil {
		result.TaskRunID = tr.ID
	}
	return result, nil
}

// reviewRunToCancel returns the tracked run a cancel request names and what
// cancelling it would do: stop it, nothing more because an earlier cancel
// did, or nothing because no such run is in progress, in which case the run
// is nil. A run still in progress is stopped even when marked cancelled,
// because an earlier cancel failed before ending it.
func (r *Reconciler) reviewRunToCancel(req webhook.ReviewTaskCancelRequest) (*taskrun.TaskRun, webhook.ReviewTaskCancelOutcome) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	tr, ok := r.taskRuns[reviewIdempotencyPrefix+req.RequestID]
	switch {
	case !ok, req.TaskRunID != "" && tr.ID != req.TaskRunID:
		return nil, webhook.ReviewTaskNotRunning
	case !tr.IsTerminal():
		return tr, webhook.ReviewTaskCancelled
	case tr.Cancelled:
		return tr, webhook.ReviewTaskAlreadyCancelled
	default:
		return nil, webhook.ReviewTaskNotRunning
	}
}

// cancelRun records a running run's cancellation, deletes its Job and ends
// the run. It holds the attempt for the whole time, so the Job's completion
// or failure cannot be handled, and no retry launched, while the run is
// being cancelled.
//
// The cancellation is stored before the Job is deleted, so a controller
// that restarts part way finds the run cancelled rather than failed. Once
// recorded it stands even if a later step fails: the run makes no further
// attempt and sends no callback, and the cancel can be sent again to delete
// the Job and end the run.
func (r *Reconciler) cancelRun(ctx context.Context, tr *taskrun.TaskRun) error {
	jobName, err := r.claimRunningAttempt(tr)
	if err != nil {
		return err
	}
	defer r.releaseJobAttempt(tr.ID)

	if err := r.recordCancellation(ctx, tr); err != nil {
		return err
	}
	if err := r.deleteAttemptJob(ctx, jobName); err != nil {
		return err
	}
	if err := r.endCancelledRun(ctx, tr); err != nil {
		return err
	}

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

// recordCancellation marks a run cancelled, with its retries spent and its
// callback recorded as not sent with the cancelled status, and stores it.
// No process then retries the run or claims its callback, before or after
// a restart.
func (r *Reconciler) recordCancellation(ctx context.Context, tr *taskrun.TaskRun) error {
	r.mu.Lock()
	tr.Cancelled = true
	tr.RetryCount = tr.MaxRetries
	tr.FailureReason = reviewCancelledReason
	tr.WatchdogTerminationReason = ""
	tr.Callback = &taskrun.CallbackDelivery{
		Status:    string(callback.StatusCancelled),
		Outcome:   taskrun.CallbackNotSent,
		Error:     reviewCancelledReason,
		UpdatedAt: time.Now(),
	}
	snapshot := *tr
	r.mu.Unlock()

	if err := r.taskRunStore.Save(ctx, &snapshot); err != nil {
		return fmt.Errorf("recording cancellation: %w", err)
	}
	return nil
}

// deleteAttemptJob deletes a run's Job in the foreground, so Kubernetes
// removes its pods with it. A Job that no longer exists counts as deleted.
func (r *Reconciler) deleteAttemptJob(ctx context.Context, jobName string) error {
	if r.k8sClient == nil {
		return fmt.Errorf("deleting job %q: %w", jobName, errNoKubernetesClient)
	}
	ctx, cancel := context.WithTimeout(ctx, jobDeleteTimeout)
	defer cancel()

	propagation := metav1.DeletePropagationForeground
	err := r.k8sClient.BatchV1().Jobs(r.namespace).Delete(ctx, jobName, metav1.DeleteOptions{
		PropagationPolicy: &propagation,
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting job %q: %w", jobName, err)
	}
	return nil
}

// endCancelledRun ends a cancelled run whose Job is gone as Failed,
// releases what the controller holds for its attempt, and stores it. A
// failed save is retried by the reconcile loop, like that of any run that
// has ended, and by the next cancel of the run.
func (r *Reconciler) endCancelledRun(ctx context.Context, tr *taskrun.TaskRun) error {
	r.mu.Lock()
	err := tr.Transition(taskrun.StateFailed)
	r.mu.Unlock()
	if err != nil {
		return err
	}

	defer r.cleanupHeartbeat(tr.ID)
	r.cancelStreamReader(tr.ID)
	r.cleanupPRMEvaluator(tr.ID)
	r.cleanupPodName(tr.ID)
	// A run ended here is deliberately left out of metrics.TaskRunsTotal:
	// its submitter stopped it, so it did not fail. The cancel requests are
	// counted by outcome in metrics.ReviewTaskCancellationsTotal, which is
	// not a count of cancelled runs.
	if tracked, _ := r.GetTaskRun(tr.IdempotencyKey); tracked == tr {
		metrics.ActiveJobs.Dec()
	}

	if err := r.saveTerminalRun(ctx, tr); err != nil {
		return fmt.Errorf("saving cancelled run: %w", err)
	}
	return nil
}

// retryUnsavedCancel saves a cancelled run whose earlier save failed and is
// still waiting to be retried. It does nothing once the run is stored.
func (r *Reconciler) retryUnsavedCancel(ctx context.Context, tr *taskrun.TaskRun) error {
	r.terminalMu.Lock()
	defer r.terminalMu.Unlock()

	pending, ok := r.terminalSaves[tr.ID]
	if !ok {
		return nil
	}
	if err := r.saveTerminalRunLocked(ctx, &pending); err != nil {
		return fmt.Errorf("saving cancelled run: %w", err)
	}
	return nil
}
