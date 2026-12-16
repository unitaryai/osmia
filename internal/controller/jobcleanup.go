package controller

import (
	"context"
	"fmt"
	"slices"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	"github.com/unitaryai/osmia/internal/jobbuilder"
)

// finishedJobTTLSeconds keeps pod logs available for troubleshooting.
const finishedJobTTLSeconds int32 = 3600

// Keep namespace-wide Job and TaskRun scans off the regular reconcile tick.
const finishedJobCleanupInterval = time.Minute

func (r *Reconciler) cleanupFinishedJobs(ctx context.Context) {
	if r.k8sClient == nil {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, jobLookupTimeout)
	defer cancel()
	jobs := r.k8sClient.BatchV1().Jobs(r.namespace)
	selector := labels.Set{"app": "osmia-agent"}.String() + "," + jobbuilder.LabelTaskRunID
	list, err := jobs.List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		r.logger.WarnContext(ctx, "could not list task run jobs for cleanup", "error", err)
		return
	}

	candidates := slices.DeleteFunc(list.Items, func(job batchv1.Job) bool {
		return job.Spec.TTLSecondsAfterFinished != nil || job.DeletionTimestamp != nil || !jobFinished(&job)
	})
	if len(candidates) == 0 {
		return
	}

	// A controller that was down at completion still needs the Job and its pod
	// to recover the result. Require the stored outcome before deleting either.
	runs, err := r.taskRunStore.List(ctx)
	if err != nil {
		r.logger.WarnContext(ctx, "could not read task runs for job cleanup", "error", err)
		return
	}
	settled := make(map[string]bool)
	for _, run := range runs {
		if run.IsTerminal() && run.PendingJobName == "" && run.MergeVerificationURL == "" &&
			(run.MergeRelease == nil || !run.MergeRelease.JobFinalizerPending) {
			settled[run.ID] = true
		}
	}

	patch := fmt.Appendf(nil, `{"spec":{"ttlSecondsAfterFinished":%d}}`, finishedJobTTLSeconds)
	for i := range candidates {
		job := &candidates[i]
		if ctx.Err() != nil {
			return
		}
		if !settled[job.Labels[jobbuilder.LabelTaskRunID]] {
			continue
		}
		_, err := jobs.Patch(ctx, job.Name, types.MergePatchType, patch, metav1.PatchOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			r.logger.WarnContext(ctx, "could not set cleanup ttl for finished task run job", "job", job.Name, "error", err)
		}
	}
}
