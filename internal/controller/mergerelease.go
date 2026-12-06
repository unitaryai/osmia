package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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
)

func (r *Reconciler) observeMergeRelease(ctx context.Context, merge reviewpoller.MergeObservation) error {
	origin, err := r.taskRunStore.Get(ctx, merge.OriginID)
	if err != nil {
		return err
	}
	if origin.MergeReleaseWatch != taskrun.MergeReleasePending || origin.VerifiedMergeRequest == nil {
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
	return r.launchMergeRelease(ctx, origin, key, request.MergeSHA)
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

func (r *Reconciler) launchMergeRelease(ctx context.Context, origin *taskrun.TaskRun, key, sha string) error {
	digest := sha256.Sum256([]byte(key))
	id := fmt.Sprintf("release-%x", digest[:24])
	tr := taskrun.New(id, key, origin.TicketID, command.Name)
	tagTaskRun(tr, origin.UseCase)
	tr.CurrentEngine, tr.MaxRetries = command.Name, 0
	tr.RepoURL = origin.RepoURL
	tr.MergeRelease = &taskrun.MergeRelease{
		RequestURL: origin.VerifiedMergeRequest.URL, SHA: sha, OriginID: origin.ID,
	}
	job, buildErr := r.buildMergeReleaseJob(ctx, tr)
	if job != nil {
		tr.JobName = job.Name
	}
	tr.MergeRelease.ClaimedAt = r.mergeReleaseClock.Now()
	if err := tr.Transition(taskrun.StateLaunching); err != nil {
		return err
	}
	if buildErr != nil {
		if _, err := failMergeReleaseLaunch(tr, "release job rejected: invalid job specification"); err != nil {
			return err
		}
	}
	claimed, err := r.taskRunStore.SaveIfState(ctx, tr, "")
	if err != nil {
		return fmt.Errorf("persisting merge release launch: %w", err)
	}
	if !claimed {
		return r.closeMergeReleaseWatch(ctx, origin.ID, "", "")
	}

	launched := tr
	var launchErr error
	if buildErr == nil {
		launched, launchErr = r.submitMergeReleaseJob(ctx, tr, job)
	}
	if launchErr == nil {
		if launched.State == taskrun.StateRunning {
			r.adoptTaskRun(launched)
			metrics.TaskRunsTotal.WithLabelValues(string(taskrun.StateRunning)).Inc()
		}
		r.deliverMergeReleaseComment(ctx, launched)
	}
	closeErr := r.closeMergeReleaseWatch(ctx, origin.ID, "", "")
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
		return r.resolveMergeReleaseJob(ctx, tr)
	}
	if code := definitiveCreateStatus(err); code != 0 {
		return r.taskRunStore.UpdateIfState(ctx, tr.ID, tr.State, func(run *taskrun.TaskRun) (bool, error) {
			return failMergeReleaseLaunch(run, fmt.Sprintf("release job rejected by kubernetes (HTTP %d)", code))
		})
	}
	if err != nil {
		return nil, fmt.Errorf("creating release job: %w", err)
	}
	if created == nil || created.Labels[jobbuilder.LabelTaskRunID] != tr.ID {
		return nil, fmt.Errorf("kubernetes did not confirm the release job identity")
	}
	return r.taskRunStore.UpdateIfState(ctx, tr.ID, tr.State, func(run *taskrun.TaskRun) (bool, error) {
		return true, run.Transition(taskrun.StateRunning)
	})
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
	task := engine.Task{ID: tr.TicketID, TicketID: tr.TicketID, TaskRunID: tr.ID, RepoURL: tr.RepoURL}
	spec, err := command.New(cfg).BuildExecutionSpec(task, r.baseEngineConfig(ctx, command.Name))
	if err != nil {
		return nil, err
	}
	spec.Env[command.MergeRequestURLEnv] = tr.MergeRelease.RequestURL
	spec.Env[command.MergeSHAEnv] = tr.MergeRelease.SHA
	job, err := r.jobBuilder.Build(tr.ID, command.Name, spec)
	if err != nil {
		return nil, err
	}
	automount := false
	job.Spec.Template.Spec.AutomountServiceAccountToken = &automount
	return job, nil
}

// Recovery cannot safely resubmit a Job because an earlier create may have succeeded.
func (r *Reconciler) resolveMergeReleaseJob(ctx context.Context, tr *taskrun.TaskRun) (*taskrun.TaskRun, error) {
	if r.k8sClient == nil {
		return nil, fmt.Errorf("no kubernetes client for merge release")
	}
	return r.taskRunStore.UpdateIfState(ctx, tr.ID, tr.State, func(run *taskrun.TaskRun) (bool, error) {
		ctx, cancel := context.WithTimeout(ctx, mergeReleaseWriteTimeout)
		defer cancel()
		if run.JobName == "" {
			run.JobName = k8sname.Label("osmia-", run.ID)
		}
		claimTime := run.MergeRelease.ClaimedAt
		if claimTime.IsZero() {
			claimTime = run.CreatedAt
		}
		expired := !r.mergeReleaseClock.Now().Before(claimTime.Add(mergeReleaseClaimTimeout))
		jobs := r.k8sClient.BatchV1().Jobs(r.namespace)
		job, err := jobs.Get(ctx, run.JobName, metav1.GetOptions{})
		if err == nil && job != nil && job.Labels[jobbuilder.LabelTaskRunID] == run.ID {
			if run.State == taskrun.StateRunning {
				return false, nil
			}
			return true, run.Transition(taskrun.StateRunning)
		}
		if (run.State != taskrun.StateRunning && expired) ||
			(run.State == taskrun.StateRunning && (err == nil || apierrors.IsNotFound(err))) {
			return failMergeReleaseLaunch(run, unknownMergeRelease)
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("resolving release job: %w", err)
		}
		return false, nil
	})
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
	if run.State == taskrun.StateQueued {
		if err := run.Transition(taskrun.StateLaunching); err != nil {
			return false, err
		}
	}
	run.Result = &engine.TaskResult{Summary: summary}
	queueMergeReleaseComment(run, run.IdempotencyKey, summary)
	return true, run.Transition(taskrun.StateFailed)
}

func (r *Reconciler) restoreMergeRelease(ctx context.Context, run *taskrun.TaskRun) error {
	originID := run.MergeRelease.OriginID
	var recoveryErr error
	switch run.State {
	case taskrun.StateQueued, taskrun.StateLaunching, taskrun.StateRunning:
		run, recoveryErr = r.resolveMergeReleaseJob(ctx, run)
	}
	if recoveryErr == nil {
		if run.State == taskrun.StateRunning {
			r.adoptTaskRun(run)
		}
		r.deliverMergeReleaseComment(ctx, run)
	}
	if originID == "" {
		return recoveryErr
	}
	return errors.Join(recoveryErr, r.closeMergeReleaseWatch(ctx, originID, "", ""))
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
	saved, err := r.taskRunStore.SaveIfState(ctx, &finished, taskrun.StateRunning)
	if err != nil {
		r.logger.ErrorContext(ctx, "saving merge release result", "task_run_id", tr.ID, "error", err)
		return
	}

	r.mu.Lock()
	tr.State, tr.UpdatedAt = finished.State, finished.UpdatedAt
	r.mu.Unlock()
	r.takeRunEvents(tr.ID)
	r.cleanupPRMEvaluator(tr.ID)
	r.cleanupPodName(tr.ID)
	r.cleanupHeartbeat(tr.ID)
	metrics.ActiveJobs.Dec()
	if saved {
		metrics.TaskRunsTotal.WithLabelValues(string(state)).Inc()
		r.deliverMergeReleaseComment(ctx, &finished)
	}
}
