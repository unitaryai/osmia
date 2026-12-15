package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/k8sname"
	"github.com/unitaryai/osmia/internal/metrics"
	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
)

const (
	unknownMergeRelease      = "release state unknown: check by hand"
	mergeReleaseClaimTimeout = 10 * time.Minute
	mergeReleaseSubmitWindow = mergeReleaseClaimTimeout - time.Minute
	mergeReleaseClaimBackoff = 100 * time.Millisecond
	mergeReleaseWriteTimeout = 4 * time.Second
	mergeReleaseJobFinalizer = "osmia.io/release-claim"
)

func (r *Reconciler) observeMergeRelease(ctx context.Context, merge reviewpoller.MergeObservation) error {
	origin, err := r.taskRunStore.Get(ctx, merge.OriginID)
	if err != nil {
		return err
	}
	if r.config.Shadow || origin.Shadow || origin.MergeReleaseWatch != taskrun.MergeReleasePending || origin.VerifiedMergeRequest == nil {
		return nil
	}
	if origin.AttemptFinishedAt == nil || origin.AttemptFinishedAt.IsZero() {
		return fmt.Errorf("merge release origin has no agent termination time")
	}
	verified := origin.VerifiedMergeRequest
	request := merge.Request
	if merge.Backend != verified.Backend || merge.Instance != verified.Instance || request.ProjectID != verified.ProjectID || request.Number != verified.Number {
		return fmt.Errorf("scm request identity differs from the verified release origin")
	}
	if request.State == "closed" {
		return r.closeMergeReleaseWatch(ctx, origin.ID, "", "")
	}
	if request.BaseBranch == "" {
		return fmt.Errorf("merged request has no target branch")
	}
	key := releaseKey(verified, request.MergeSHA)
	if request.BaseBranch != verified.TargetBranch {
		return r.closeMergeReleaseWatch(ctx, origin.ID, key, "Release was not started because the MR target changed.")
	}
	if request.MergeSHA == "" {
		return fmt.Errorf("merged request has no merge sha")
	}
	if request.MergedAt.IsZero() {
		return fmt.Errorf("merged request has no merge time")
	}
	stored, err := r.taskRunStore.UpdateIfState(ctx, origin.ID, taskrun.StateSucceeded, func(run *taskrun.TaskRun) (bool, error) {
		if run.MergeReleaseWatch != taskrun.MergeReleasePending || run.ObservedMerge != nil {
			return false, nil
		}
		run.ObservedMerge = &taskrun.ObservedMerge{SHA: request.MergeSHA, MergedAt: request.MergedAt}
		return true, nil
	})
	if err != nil || stored.MergeReleaseWatch != taskrun.MergeReleasePending {
		return err
	}
	return r.reconcileMergeReleaseTrain(ctx, verified.Destination())
}

func releaseKey(request *taskrun.VerifiedMergeRequest, sha string) string {
	return fmt.Sprintf("%s/%s/%d/!%d@%s", request.Backend, request.Instance, request.ProjectID, request.Number, sha)
}

func (r *Reconciler) closeMergeReleaseWatch(ctx context.Context, originID, key, summary string) error {
	current, err := r.taskRunStore.Get(ctx, originID)
	if err != nil || current.MergeReleaseWatch != taskrun.MergeReleasePending {
		return err
	}
	closed, err := r.taskRunStore.UpdateIfState(ctx, originID, taskrun.StateSucceeded, func(run *taskrun.TaskRun) (bool, error) {
		if run.MergeReleaseWatch != taskrun.MergeReleasePending {
			return false, nil
		}
		run.MergeReleaseWatch = taskrun.MergeReleaseClosed
		if summary != "" {
			queueMergeReleaseComment(run, key, summary)
		}
		return true, nil
	})
	if err == nil {
		r.deliverMergeReleaseComment(ctx, closed)
	}
	return err
}

func (r *Reconciler) newMergeReleaseClaim(origin *taskrun.TaskRun, key string) (*taskrun.TaskRun, error) {
	digest := sha256.Sum256([]byte(key))
	id := fmt.Sprintf("release-%x", digest[:24])
	tr := taskrun.New(id, key, origin.TicketID, command.Name)
	tagTaskRun(tr, origin.UseCase)
	tr.CurrentEngine, tr.MaxRetries = command.Name, 0
	tr.RepoURL = origin.RepoURL
	tr.ConcurrencyKey = origin.ConcurrencyKey
	tr.ParentTicketID = origin.ParentTicketID
	tr.MergeRelease = &taskrun.MergeRelease{
		SHA: origin.ObservedMerge.SHA, OriginID: origin.ID,
		Request: *origin.VerifiedMergeRequest, MergedAt: origin.ObservedMerge.MergedAt, JobFinalizerPending: true,
	}
	tr.JobName = k8sname.Label("osmia-", tr.ID)
	tr.MergeRelease.ClaimedAt = r.mergeReleaseClock.Now()
	if err := tr.Transition(taskrun.StateLaunching); err != nil {
		return nil, err
	}
	return tr, nil
}

func (r *Reconciler) launchClaimedMergeRelease(ctx context.Context, tr *taskrun.TaskRun) error {
	job, buildErr := r.buildMergeReleaseJob(ctx, tr)
	var launched *taskrun.TaskRun
	var launchErr error
	if buildErr == nil {
		launched, launchErr = r.submitMergeReleaseJob(ctx, tr, job)
	} else {
		launched, launchErr = r.taskRunStore.UpdateIfState(ctx, tr.ID, tr.State, func(run *taskrun.TaskRun) (bool, error) {
			return failMergeReleaseLaunch(run, "release job rejected: invalid job specification")
		})
	}
	if launchErr == nil {
		if launched.State == taskrun.StateRunning {
			r.adoptTaskRun(launched)
			metrics.TaskRunsTotal.WithLabelValues(string(taskrun.StateRunning)).Inc()
		}
		r.deliverMergeReleaseComment(ctx, launched)
	}
	closeErr := r.closeMergeReleaseWatch(ctx, tr.MergeRelease.OriginID, "", "")
	return errors.Join(launchErr, closeErr)
}

// Submit before recovery can expire the claim to keep a paused owner from creating a late Job.
func (r *Reconciler) submitMergeReleaseJob(ctx context.Context, tr *taskrun.TaskRun, job *batchv1.Job) (*taskrun.TaskRun, error) {
	deadline := tr.MergeRelease.ClaimedAt.Add(mergeReleaseSubmitWindow)
	claimCtx, cancelClaim := context.WithDeadline(ctx, deadline)
	defer cancelClaim()
	current, err := r.readMergeReleaseClaim(claimCtx, tr.ID, deadline)
	if err != nil {
		return nil, err
	}
	if current == nil {
		return tr, nil
	}
	if current.State != taskrun.StateLaunching || current.MergeRelease == nil ||
		!current.MergeRelease.ClaimedAt.Equal(tr.MergeRelease.ClaimedAt) ||
		!r.mergeReleaseClock.Now().Before(deadline) {
		return current, nil
	}
	createCtx, cancel := context.WithTimeout(claimCtx, mergeReleaseWriteTimeout)
	defer cancel()
	if createCtx.Err() != nil {
		return current, nil
	}
	created, err := r.k8sClient.BatchV1().Jobs(r.namespace).Create(createCtx, job, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		run, _, err := r.resolveMergeReleaseJob(ctx, tr)
		return run, err
	}
	if code := definitiveCreateStatus(err); code != 0 {
		return r.taskRunStore.UpdateIfState(ctx, tr.ID, tr.State, func(run *taskrun.TaskRun) (bool, error) {
			return failMergeReleaseLaunch(run, fmt.Sprintf("release job rejected by kubernetes (HTTP %d)", code))
		})
	}
	if err != nil {
		return nil, fmt.Errorf("creating release job: %w", err)
	}
	if !releaseOwnsJob(created, tr.ID) {
		return nil, fmt.Errorf("kubernetes did not confirm the release job identity")
	}
	run, err := r.taskRunStore.UpdateIfState(ctx, tr.ID, tr.State, func(run *taskrun.TaskRun) (bool, error) {
		return true, run.Transition(taskrun.StateRunning)
	})
	if err == nil {
		r.releaseMergeJobFinalizer(ctx, run, created)
	}
	return run, err
}

func (r *Reconciler) readMergeReleaseClaim(ctx context.Context, id string, deadline time.Time) (*taskrun.TaskRun, error) {
	var lastErr error
	for ctx.Err() == nil && r.mergeReleaseClock.Now().Before(deadline) {
		current, err := r.taskRunStore.Get(ctx, id)
		if err == nil {
			return current, nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
		case <-time.After(mergeReleaseClaimBackoff):
		}
	}
	if lastErr != nil {
		return nil, fmt.Errorf("checking release claim before the submission deadline: %w", lastErr)
	}
	return nil, nil
}

func (r *Reconciler) buildMergeReleaseJob(ctx context.Context, tr *taskrun.TaskRun) (*batchv1.Job, error) {
	if r.k8sClient == nil || r.jobBuilder == nil {
		return nil, fmt.Errorf("merge releases require a kubernetes client and job builder")
	}
	cfg := *r.config.Engines.Command
	cfg.Command = r.config.MergeRelease.Command
	if deadline := r.config.MergeRelease.ActiveDeadlineSeconds; deadline > 0 {
		cfg.ActiveDeadlineSeconds = deadline
	}
	task := engine.Task{ID: tr.TicketID, TicketID: tr.TicketID, TaskRunID: tr.ID, RepoURL: tr.RepoURL}
	spec, err := command.New(cfg).BuildExecutionSpec(task, r.baseEngineConfig(ctx, command.Name))
	if err != nil {
		return nil, err
	}
	spec.Env[command.MergeRequestURLEnv] = tr.MergeRelease.Request.URL
	spec.Env[command.MergeSHAEnv] = tr.MergeRelease.SHA
	// The release command gets no Kubernetes API token, whatever the agent Job has.
	spec.ServiceAccountToken = false
	job, err := r.jobBuilder.Build(tr.ID, command.Name, spec)
	if err != nil {
		return nil, err
	}
	automount := false
	job.Spec.Template.Spec.AutomountServiceAccountToken = &automount
	// Keep the deterministic name reserved until Kubernetes' acknowledgement is durable.
	job.Finalizers = append(job.Finalizers, mergeReleaseJobFinalizer)
	return job, nil
}

func (r *Reconciler) releaseMergeJobFinalizer(ctx context.Context, run *taskrun.TaskRun, job *batchv1.Job) {
	if r.k8sClient == nil || !run.MergeRelease.JobFinalizerPending {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, mergeReleaseWriteTimeout)
	defer cancel()
	jobs := r.k8sClient.BatchV1().Jobs(r.namespace)
	if job == nil {
		var err error
		job, err = jobs.Get(ctx, run.JobName, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			r.logger.WarnContext(ctx, "looking up merge job finalizer", "job", run.JobName, "error", err)
			return
		}
	}
	if releaseOwnsJob(job, run.ID) {
		if index := slices.Index(job.Finalizers, mergeReleaseJobFinalizer); index >= 0 {
			// Test the Job identity and finalizer list before removing our entry.
			patch, err := json.Marshal([]map[string]any{
				{"op": "test", "path": "/metadata/finalizers", "value": job.Finalizers},
				{"op": "test", "path": "/metadata/labels/osmia.io~1task-run-id", "value": run.ID},
				{"op": "remove", "path": fmt.Sprintf("/metadata/finalizers/%d", index)},
			})
			if err == nil {
				_, err = jobs.Patch(ctx, job.Name, types.JSONPatchType, patch, metav1.PatchOptions{})
			}
			if err != nil && !apierrors.IsNotFound(err) {
				r.logger.WarnContext(ctx, "releasing merge job finalizer", "job", job.Name, "error", err)
				return
			}
		}
	}
	_, err := r.taskRunStore.UpdateIfState(ctx, run.ID, run.State, func(stored *taskrun.TaskRun) (bool, error) {
		if !stored.MergeRelease.JobFinalizerPending {
			return false, nil
		}
		release := *stored.MergeRelease
		release.JobFinalizerPending = false
		stored.MergeRelease = &release
		return true, nil
	})
	if err != nil {
		r.logger.WarnContext(ctx, "recording merge job finalizer cleanup", "task_run_id", run.ID, "error", err)
	}
}

func (r *Reconciler) resolveMergeReleaseJob(ctx context.Context, tr *taskrun.TaskRun) (*taskrun.TaskRun, bool, error) {
	if r.k8sClient == nil {
		return nil, false, fmt.Errorf("no kubernetes client for merge release")
	}
	lookupCtx, cancel := context.WithTimeout(ctx, mergeReleaseWriteTimeout)
	defer cancel()
	expired := !r.mergeReleaseClock.Now().Before(tr.MergeRelease.ClaimedAt.Add(mergeReleaseClaimTimeout))
	job, lookupErr := r.k8sClient.BatchV1().Jobs(r.namespace).Get(lookupCtx, tr.JobName, metav1.GetOptions{})
	missing := apierrors.IsNotFound(lookupErr)
	if lookupErr != nil && !missing {
		return nil, false, fmt.Errorf("resolving release job: %w", lookupErr)
	}

	owned := releaseOwnsJob(job, tr.ID)
	canSettle := !owned && (tr.State == taskrun.StateRunning || expired)
	if canSettle {
		active, err := r.releaseHasActivePods(lookupCtx, tr.ID)
		if err != nil {
			return nil, false, err
		}
		canSettle = !active
	}

	var missingExpired bool
	var confirmed *batchv1.Job
	resolved, err := r.taskRunStore.UpdateIfState(ctx, tr.ID, tr.State, func(run *taskrun.TaskRun) (bool, error) {
		// A new claim needs observations of its own before it can be re-armed or failed.
		if run.MergeRelease == nil || !run.MergeRelease.ClaimedAt.Equal(tr.MergeRelease.ClaimedAt) || run.JobName != tr.JobName {
			return false, nil
		}
		if owned {
			confirmed = job
			if run.State == taskrun.StateRunning {
				return false, nil
			}
			return true, run.Transition(taskrun.StateRunning)
		}
		if !canSettle {
			return false, nil
		}
		if run.State == taskrun.StateLaunching && missing {
			missingExpired = true
			return false, nil
		}
		return failMergeReleaseLaunch(run, unknownMergeRelease)
	})
	if err == nil && confirmed != nil {
		r.releaseMergeJobFinalizer(ctx, resolved, confirmed)
	}
	return resolved, missingExpired, err
}

func releaseOwnsJob(job *batchv1.Job, runID string) bool {
	return job != nil && job.Labels[jobbuilder.LabelTaskRunID] == runID
}

func (r *Reconciler) releaseHasActivePods(ctx context.Context, runID string) (bool, error) {
	selector := labels.Set{jobbuilder.LabelTaskRunID: runID}.String()
	pods, err := r.k8sClient.CoreV1().Pods(r.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return false, fmt.Errorf("listing pods for missing release job: %w", err)
	}
	for _, pod := range pods.Items {
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
			return true, nil
		}
	}
	return false, nil
}

func definitiveCreateStatus(err error) int32 {
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		code := status.Status().Code
		if code >= 400 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests {
			return code
		}
	}
	return 0
}

func failMergeReleaseLaunch(run *taskrun.TaskRun, summary string) (bool, error) {
	if err := run.Transition(taskrun.StateFailed); err != nil {
		return false, err
	}
	run.Result = &engine.TaskResult{Summary: summary}
	queueMergeReleaseComment(run, run.IdempotencyKey, summary)
	return true, nil
}

func (r *Reconciler) restoreMergeRelease(ctx context.Context, run *taskrun.TaskRun) error {
	var err error
	var missingExpired bool
	switch run.State {
	case taskrun.StateLaunching, taskrun.StateRunning:
		run, missingExpired, err = r.resolveMergeReleaseJob(ctx, run)
	}
	if err != nil {
		return err
	}
	if missingExpired {
		if !r.config.MergeRelease.Enabled {
			return nil
		}
		return r.retryExpiredReleaseClaim(ctx, run)
	}
	if run.State == taskrun.StateRunning {
		r.adoptTaskRun(run)
	} else if run.IsTerminal() {
		r.settleTrackedMergeRelease(run)
		r.releaseMergeJobFinalizer(ctx, run, nil)
	}
	r.deliverMergeReleaseComment(ctx, run)
	return nil
}

func (r *Reconciler) finishMergeRelease(ctx context.Context, tr *taskrun.TaskRun, state taskrun.State, summary string) {
	r.mu.RLock()
	finished := *tr
	r.mu.RUnlock()
	if finished.Result != nil && finished.Result.Summary != "" {
		summary = finished.Result.Summary
	}
	if err := finished.Transition(state); err != nil {
		r.logger.ErrorContext(ctx, "transitioning merge release", "task_run_id", tr.ID, "error", err)
		return
	}
	queueMergeReleaseComment(&finished, tr.IdempotencyKey, summary)
	var saved bool
	stored, err := r.taskRunStore.UpdateIfState(ctx, tr.ID, taskrun.StateRunning, func(run *taskrun.TaskRun) (bool, error) {
		finished.MergeRelease = run.MergeRelease
		*run = finished
		saved = true
		return true, nil
	})
	if err != nil {
		r.logger.ErrorContext(ctx, "saving merge release result", "task_run_id", tr.ID, "error", err)
		return
	}

	r.settleTrackedMergeRelease(stored)
	if saved {
		metrics.TaskRunsTotal.WithLabelValues(string(state)).Inc()
		r.deliverMergeReleaseComment(ctx, &finished)
	}
}

func (r *Reconciler) settleTrackedMergeRelease(finished *taskrun.TaskRun) {
	r.mu.Lock()
	tr := r.taskRuns[finished.IdempotencyKey]
	if tr == nil || tr.State != taskrun.StateRunning {
		r.mu.Unlock()
		return
	}
	tr.State, tr.UpdatedAt = finished.State, finished.UpdatedAt
	r.mu.Unlock()
	r.cancelStreamReader(tr.ID)
	r.takeRunEvents(tr.ID)
	r.cleanupPRMEvaluator(tr.ID)
	r.cleanupPodName(tr.ID)
	r.cleanupHeartbeat(tr.ID)
	metrics.ActiveJobs.Dec()
}
