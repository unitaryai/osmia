package controller

import (
	"context"
	"crypto/sha256"
	"fmt"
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
	unknownMergeRelease = "release state unknown: check by hand"
	// Bound external calls made while holding the TaskRun store's write lock.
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
	verified := origin.VerifiedMergeRequest
	request := merge.Request
	if merge.Backend != verified.Backend || request.ProjectID != verified.ProjectID || request.Number != verified.Number {
		return fmt.Errorf("scm request identity differs from the verified release origin")
	}
	if request.State == "closed" {
		return r.closeMergeReleaseWatch(ctx, origin.ID, "")
	}
	if request.BaseBranch == "" {
		return fmt.Errorf("merged request has no target branch")
	}
	key := releaseKey(verified, request.MergeSHA)
	if request.BaseBranch != verified.TargetBranch {
		return r.closeMergeReleaseWatch(ctx, origin.ID, releaseComment(key, "Release was not started because the MR target changed."))
	}
	if request.MergeSHA == "" {
		return fmt.Errorf("merged request has no merge sha")
	}
	return r.launchMergeRelease(ctx, origin, key, request.MergeSHA)
}

func releaseKey(request *taskrun.VerifiedMergeRequest, sha string) string {
	return fmt.Sprintf("%s/%d/!%d@%s", request.Backend, request.ProjectID, request.Number, sha)
}

func releaseComment(key, summary string) string {
	return fmt.Sprintf("Release %s\n\n%s", key, summary)
}

func (r *Reconciler) closeMergeReleaseWatch(ctx context.Context, originID, comment string) error {
	closed, err := r.taskRunStore.UpdateIfState(ctx, originID, taskrun.StateSucceeded, func(run *taskrun.TaskRun) (bool, error) {
		if run.MergeReleaseWatch != taskrun.MergeReleasePending {
			return false, nil
		}
		run.MergeReleaseWatch = taskrun.MergeReleaseClosed
		run.CommentPending = comment
		return true, nil
	})
	if err == nil && closed.CommentPending != "" {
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
	tr.MergeRelease = &taskrun.MergeRelease{RequestURL: origin.VerifiedMergeRequest.URL, SHA: sha, OriginID: origin.ID}
	job, err := r.buildMergeReleaseJob(ctx, tr)
	if err != nil {
		return err
	}
	tr.JobName = job.Name
	if err := tr.Transition(taskrun.StateLaunching); err != nil {
		return err
	}
	claimed, err := r.taskRunStore.SaveIfState(ctx, tr, "")
	if err != nil {
		return fmt.Errorf("persisting merge release launch: %w", err)
	}
	var running *taskrun.TaskRun
	if claimed {
		running, err = r.resolveMergeReleaseJob(ctx, tr, job)
	} else {
		running, err = r.adoptObservedMergeRelease(ctx, tr.ID)
	}
	if err != nil {
		return err
	}
	if running.State == taskrun.StateRunning {
		r.adoptTaskRun(running)
		if claimed {
			metrics.TaskRunsTotal.WithLabelValues(string(taskrun.StateRunning)).Inc()
		}
	}
	return r.closeMergeReleaseWatch(ctx, origin.ID, "")
}

func (r *Reconciler) adoptObservedMergeRelease(ctx context.Context, id string) (*taskrun.TaskRun, error) {
	run, err := r.taskRunStore.Get(ctx, id)
	if err != nil || (run.State != taskrun.StateLaunching && run.State != taskrun.StateQueued) {
		return run, err
	}
	name := run.JobName
	if name == "" {
		name = k8sname.Label("osmia-", run.ID)
	}
	exists, err := r.jobExists(ctx, name)
	if err != nil {
		return nil, err
	}
	if !exists {
		// A different controller may still be between claiming and creating the Job.
		return nil, fmt.Errorf("claimed release job is not observable")
	}
	return r.resolveMergeReleaseJob(ctx, run, nil)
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

// resolveMergeReleaseJob serialises creation with recovery. Only the controller
// that inserted Launching supplies a Job to create.
func (r *Reconciler) resolveMergeReleaseJob(ctx context.Context, tr *taskrun.TaskRun, create *batchv1.Job) (*taskrun.TaskRun, error) {
	return r.taskRunStore.UpdateIfState(ctx, tr.ID, tr.State, func(run *taskrun.TaskRun) (bool, error) {
		ctx, cancel := context.WithTimeout(ctx, mergeReleaseWriteTimeout)
		defer cancel()
		if run.JobName == "" {
			run.JobName = k8sname.Label("osmia-", run.ID)
		}
		jobs := r.k8sClient.BatchV1().Jobs(r.namespace)
		job, err := jobs.Get(ctx, run.JobName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) && create != nil {
			job, err = jobs.Create(ctx, create, metav1.CreateOptions{})
			if apierrors.IsAlreadyExists(err) {
				job, err = jobs.Get(ctx, run.JobName, metav1.GetOptions{})
			}
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("resolving release job: %w", err)
		}
		if run.State == taskrun.StateQueued {
			if err := run.Transition(taskrun.StateLaunching); err != nil {
				return false, err
			}
		}
		if job == nil || job.Labels[jobbuilder.LabelTaskRunID] != run.ID {
			run.Result = &engine.TaskResult{Summary: unknownMergeRelease}
			run.CommentPending = releaseComment(run.IdempotencyKey, unknownMergeRelease)
			return true, run.Transition(taskrun.StateFailed)
		}
		if run.State == taskrun.StateRunning {
			return false, nil
		}
		return true, run.Transition(taskrun.StateRunning)
	})
}

func (r *Reconciler) restoreMergeRelease(ctx context.Context, run *taskrun.TaskRun) error {
	switch run.State {
	case taskrun.StateQueued, taskrun.StateLaunching, taskrun.StateRunning:
		var err error
		run, err = r.resolveMergeReleaseJob(ctx, run, nil)
		if err != nil {
			return err
		}
	}
	if run.MergeRelease.OriginID != "" {
		if err := r.closeMergeReleaseWatch(ctx, run.MergeRelease.OriginID, ""); err != nil {
			return err
		}
	}
	if run.State == taskrun.StateRunning {
		r.adoptTaskRun(run)
	}
	if run.CommentPending != "" {
		r.deliverMergeReleaseComment(ctx, run)
	}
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
	finished.CommentPending = releaseComment(tr.IdempotencyKey, summary)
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

func (r *Reconciler) deliverMergeReleaseComment(ctx context.Context, run *taskrun.TaskRun) {
	if r.ticketing == nil || run.CommentPending == "" {
		return
	}
	_, err := r.taskRunStore.UpdateIfState(ctx, run.ID, run.State, func(pending *taskrun.TaskRun) (bool, error) {
		if pending.CommentPending == "" {
			return false, nil
		}
		ctx, cancel := context.WithTimeout(ctx, mergeReleaseWriteTimeout)
		defer cancel()
		if err := r.ticketing.AddComment(ctx, pending.TicketID, pending.CommentPending); err != nil {
			return false, err
		}
		pending.CommentPending = ""
		return true, nil
	})
	if err != nil {
		r.logger.ErrorContext(ctx, "delivering merge release comment", "task_run_id", run.ID, "error", err)
	}
}

func (r *Reconciler) pollMergeReleaseComments(ctx context.Context) {
	if r.taskRunStore == nil {
		return
	}
	runs, err := r.taskRunStore.ListPendingComments(ctx)
	if err != nil {
		r.logger.ErrorContext(ctx, "reading merge release comments", "error", err)
		return
	}
	for _, run := range runs {
		r.deliverMergeReleaseComment(ctx, run)
	}
}
