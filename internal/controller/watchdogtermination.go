package controller

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/unitaryai/osmia/internal/taskrun"
)

func (r *Reconciler) requestWatchdogTermination(tr *taskrun.TaskRun, jobName, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if tr.State != taskrun.StateRunning || tr.JobName != jobName || jobName == "" {
		return
	}
	if tr.WatchdogTerminationReason == "" {
		tr.WatchdogTerminationReason = reason
	}
}

func (r *Reconciler) watchdogTerminationFor(tr *taskrun.TaskRun) string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return tr.WatchdogTerminationReason
}

func (r *Reconciler) deleteWatchdogJob(ctx context.Context, tr *taskrun.TaskRun) {
	r.mu.RLock()
	pending := *tr
	r.mu.RUnlock()
	if err := r.taskRunStore.Save(ctx, &pending); err != nil {
		r.logger.WarnContext(ctx, "will retry saving watchdog termination before deleting job",
			"task_run_id", tr.ID, "error", err)
		return
	}

	propagation := metav1.DeletePropagationForeground
	err := r.k8sClient.BatchV1().Jobs(r.namespace).Delete(ctx, tr.JobName, metav1.DeleteOptions{
		PropagationPolicy: &propagation,
	})
	if err != nil && !apierrors.IsNotFound(err) {
		r.logger.WarnContext(ctx, "will retry deleting watchdog Job", "job", tr.JobName, "error", err)
	}
}

func (r *Reconciler) finishWatchdogTermination(ctx context.Context, tr *taskrun.TaskRun, reason string) {
	format, streams := r.streamFormatFor(tr.CurrentEngine)
	r.failJob(ctx, tr, reason, !streams || !format.FinalResult)
	if r.approvalBackend != nil {
		_ = r.approvalBackend.CancelPending(ctx, tr.ID)
	}
}
