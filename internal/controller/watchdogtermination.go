package controller

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/unitaryai/osmia/internal/taskrun"
)

type watchdogTermination struct {
	jobName string
	reason  string
}

func (r *Reconciler) requestWatchdogTermination(tr *taskrun.TaskRun, jobName, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if tr.State != taskrun.StateRunning || tr.JobName != jobName || jobName == "" {
		return
	}
	if r.watchdogTerminations == nil {
		r.watchdogTerminations = make(map[string]watchdogTermination)
	}
	r.watchdogTerminations[tr.ID] = watchdogTermination{jobName: jobName, reason: reason}
}

func (r *Reconciler) watchdogTerminationFor(tr *taskrun.TaskRun) string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	pending := r.watchdogTerminations[tr.ID]
	if pending.jobName == tr.JobName {
		return pending.reason
	}
	return ""
}

func (r *Reconciler) deleteWatchdogJob(ctx context.Context, tr *taskrun.TaskRun) {
	propagation := metav1.DeletePropagationForeground
	err := r.k8sClient.BatchV1().Jobs(r.namespace).Delete(ctx, tr.JobName, metav1.DeleteOptions{
		PropagationPolicy: &propagation,
	})
	if err != nil && !apierrors.IsNotFound(err) {
		r.logger.WarnContext(ctx, "will retry deleting watchdog Job", "job", tr.JobName, "error", err)
	}
}

func (r *Reconciler) finishWatchdogTermination(ctx context.Context, tr *taskrun.TaskRun, reason string) {
	r.mu.Lock()
	delete(r.watchdogTerminations, tr.ID)
	r.mu.Unlock()
	r.handleJobFailed(ctx, tr, reason)
	if r.approvalBackend != nil {
		_ = r.approvalBackend.CancelPending(ctx, tr.ID)
	}
}
