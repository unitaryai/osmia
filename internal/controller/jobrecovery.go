package controller

import (
	"context"
	"slices"
	"sort"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/unitaryai/osmia/internal/metrics"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

// jobRecoveryCounts summarises what restoreRunningJobs did, for its log line.
type jobRecoveryCounts struct {
	restored   int
	jobGone    int
	tournament int
	failed     int
}

func (r *Reconciler) recoverJobs(ctx context.Context) bool {
	recovered := r.restoreRunningJobs(ctx)
	r.jobsRecovered.Store(recovered)
	if !recovered {
		return false
	}
	if r.onJobsRecovered != nil && ctx.Err() == nil {
		r.onJobsRecovered()
	}
	return true
}

// restoreRunningJobs re-adopts existing Jobs and settles missing replacement Jobs.
//
// The controller tracks running TaskRuns in memory only, and checks Job
// status only for the runs it is tracking. Before this, a restart (an
// eviction, a rollout, the autoscaler moving the pod) left every running Job
// unwatched: the agent finished its work, but the result was never
// collected, the ticket was never completed, and the concurrency limit no
// longer counted the Job. Each run whose Job still exists is put back under
// tracking and its log is read again from the start, so the final result
// event, which carries the merge request URL, is captured as usual.
//
// It reports whether recovery is complete. It is not when the store or a Job
// lookup failed, which is usually a passing API error; Run then calls it
// again on later ticks until it completes, and starts no new work meanwhile. Runs already adopted are skipped
// on those passes, because adoption never replaces a tracked key.
func (r *Reconciler) restoreRunningJobs(ctx context.Context) bool {
	if r.taskRunStore == nil || r.k8sClient == nil {
		return true
	}

	// Webhooks can dispatch concurrently with startup recovery.
	r.shadowDispatchMu.Lock()
	defer r.shadowDispatchMu.Unlock()

	runs, err := r.taskRunStore.List(ctx)
	if err != nil {
		r.logger.WarnContext(ctx, "could not read task runs to restore running jobs; will try again",
			"error", err,
		)
		return false
	}

	counts := r.adoptRunningJobs(ctx, runs)
	for _, run := range runs {
		if r.config.Shadow || run.Shadow {
			continue
		}
		if run.MergeRelease != nil {
			if run.IsTerminal() && run.CommentPending == "" && !run.MergeRelease.JobFinalizerPending {
				continue
			}
			if err := r.restoreMergeRelease(ctx, run); err != nil {
				r.logger.ErrorContext(ctx, "recovering merge release", "task_run_id", run.ID, "error", err)
				counts.failed++
			}
		} else if run.CommentPending != "" {
			r.deliverMergeReleaseComment(ctx, run)
		}
	}

	r.logger.InfoContext(ctx, "restored running jobs from persisted task runs",
		"restored", counts.restored,
		"job_gone", counts.jobGone,
		"skipped_tournament", counts.tournament,
		"recovery_failed", counts.failed,
	)
	return counts.failed == 0 && (!r.config.Shadow || r.liveJobsDrained(ctx, runs))
}

func (r *Reconciler) liveJobsDrained(ctx context.Context, runs []*taskrun.TaskRun) bool {
	for _, tr := range runs {
		if tr.Shadow || recoveryJobName(tr) == "" {
			continue
		}
		if !r.liveJobDrained(ctx, tr.JobName) ||
			(tr.PendingJobName != tr.JobName && !r.liveJobDrained(ctx, tr.PendingJobName)) {
			return false
		}
	}
	return true
}

func (r *Reconciler) liveJobDrained(ctx context.Context, jobName string) bool {
	if jobName == "" {
		return true
	}
	job, err := r.k8sClient.BatchV1().Jobs(r.namespace).Get(ctx, jobName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true
	}
	if err != nil {
		r.logger.WarnContext(ctx, "could not check live job before shadow admission; will retry", "job", jobName, "error", err)
		return false
	}
	if !slices.ContainsFunc(job.Status.Conditions, func(condition batchv1.JobCondition) bool {
		return condition.Status == corev1.ConditionTrue && (condition.Type == batchv1.JobComplete || condition.Type == batchv1.JobFailed)
	}) {
		r.logger.InfoContext(ctx, "waiting for live job before admitting shadow work", "job", jobName)
		return false
	}
	return true
}

// adoptRunningJobs re-adopts each restorable run whose Job still exists and
// starts its stream reader.
func (r *Reconciler) adoptRunningJobs(ctx context.Context, runs []*taskrun.TaskRun) jobRecoveryCounts {
	var counts jobRecoveryCounts
	for _, tr := range runningTaskRunsToRestore(runs) {
		if tr.MergeRelease != nil || tr.MergeVerificationURL != "" {
			continue
		}
		if r.config.Shadow && !tr.Shadow {
			continue
		}

		if tr.TournamentID != "" {
			// Tournament progress is held by the in-memory coordinator, which
			// a restart has lost; a lone candidate cannot be completed.
			r.logger.WarnContext(ctx, "not restoring tournament task run; tournament state does not survive a restart",
				"task_run_id", tr.ID,
				"tournament_id", tr.TournamentID,
			)
			counts.tournament++
			continue
		}

		if _, tracked := r.GetTaskRun(tr.IdempotencyKey); tracked {
			continue
		}

		if tr.Shadow {
			restored, gone, err := r.restoreShadowJob(ctx, tr)
			switch {
			case err != nil:
				r.logger.WarnContext(ctx, "could not recover shadow job; will try again",
					"task_run_id", tr.ID, "error", err)
				counts.failed++
			case gone:
				counts.jobGone++
			case restored:
				counts.restored++
			}
			continue
		}

		if tr.State == taskrun.StateQueued {
			if err := r.recoverReviewClaim(ctx, tr); err != nil {
				r.logger.WarnContext(ctx, "could not recover review claim", "task_run_id", tr.ID, "error", err)
				counts.failed++
			}
			continue
		}

		jobName := recoveryJobName(tr)
		exists, err := r.jobExists(ctx, jobName)
		switch {
		case err != nil:
			r.logger.WarnContext(ctx, "could not check job of running task run; not restoring it",
				"task_run_id", tr.ID,
				"job", jobName,
				"error", err,
			)
			counts.failed++
			continue
		case !exists:
			if tr.State == taskrun.StateRetrying {
				failed := *tr
				if err := r.failIfRelaunchDidNotStart(ctx, &failed, "replacement job"); err != nil {
					r.logger.WarnContext(ctx, "could not settle retrying task run",
						"task_run_id", tr.ID,
						"error", err,
					)
					counts.failed++
					continue
				}
			}
			if tr.State == taskrun.StateRunning && tr.ReviewPRURL != "" {
				if err := r.retireMissingReviewJob(ctx, tr); err != nil {
					r.logger.WarnContext(ctx, "could not retire missing review job", "task_run_id", tr.ID, "error", err)
					counts.failed++
				}
			}
			counts.jobGone++
			continue
		}

		if tr.State == taskrun.StateRetrying {
			recovered, err := r.restoreRetryingRun(ctx, tr)
			if err != nil {
				r.logger.WarnContext(ctx, "could not restore retrying task run",
					"task_run_id", tr.ID,
					"job", jobName,
					"error", err,
				)
				counts.failed++
				continue
			}
			tr = recovered
		}

		if r.adoptTaskRun(tr) {
			counts.restored++
		}
	}
	return counts
}

func (r *Reconciler) restoreRetryingRun(ctx context.Context, tr *taskrun.TaskRun) (*taskrun.TaskRun, error) {
	recovered := *tr
	if err := r.markRelaunchRunning(&recovered); err != nil {
		return nil, err
	}
	if tr.PendingJobName == "" {
		// Keep the failed attempt on disk until the poller reprocesses it.
		return &recovered, nil
	}
	if err := r.taskRunStore.Save(ctx, &recovered); err != nil {
		return nil, err
	}
	return &recovered, nil
}

// jobExists reports whether the named Job is still in the cluster.
func (r *Reconciler) jobExists(ctx context.Context, jobName string) (bool, error) {
	_, err := r.k8sClient.BatchV1().Jobs(r.namespace).Get(ctx, jobName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// adoptTaskRun puts a persisted TaskRun back under tracking, together with
// its engine fallback chain and the ticket details completion handling reads
// from the ticket cache. It
// returns false when the idempotency key is already tracked, so a run this
// process has started since is never replaced by a stale copy.
func (r *Reconciler) adoptTaskRun(tr *taskrun.TaskRun) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, tracked := r.taskRuns[tr.IdempotencyKey]; tracked {
		return false
	}
	if tr.MergeRelease != nil || tr.MergeVerificationURL != "" {
		snapshot := *tr
		tr = &snapshot
	}
	r.trackRun(tr.IdempotencyKey, tr)
	if len(tr.EngineChain) > 0 {
		// Runs persisted before the chain was recorded have none, and so
		// cannot fall back to another engine if they fail.
		r.engineChains[tr.IdempotencyKey] = tr.EngineChain
	}

	cacheKey := ticketCacheKey(tr)
	if _, cached := r.ticketCache[cacheKey]; !cached && r.hasTicketLifecycle(tr) {
		r.ticketCache[cacheKey] = ticketing.Ticket{
			ID:          tr.TicketID,
			Title:       tr.TicketTitle,
			Description: tr.TicketDescription,
			RepoURL:     tr.RepoURL,
			ExternalURL: tr.TicketURL,
			Labels:      slices.Clone(tr.TicketLabels),
		}
	}
	metrics.ActiveJobs.Inc()
	if tr.MergeVerificationURL == "" {
		if format, ok := r.streamFormatFor(tr.CurrentEngine); ok {
			r.startStreamReaderLocked(tr, format)
		}
	}
	return true
}

// runningTaskRunsToRestore considers only the latest run per idempotency key,
// so a newer finished run prevents a superseded Job from being adopted.
func runningTaskRunsToRestore(runs []*taskrun.TaskRun) []*taskrun.TaskRun {
	latest := make(map[string]*taskrun.TaskRun)
	for _, tr := range runs {
		if prev, ok := latest[tr.IdempotencyKey]; ok && !tr.UpdatedAt.After(prev.UpdatedAt) {
			continue
		}
		latest[tr.IdempotencyKey] = tr
	}

	out := make([]*taskrun.TaskRun, 0, len(latest))
	for _, tr := range latest {
		if recoveryJobName(tr) != "" ||
			(tr.Shadow && (tr.State == taskrun.StateRunning || tr.State == taskrun.StateReserved)) {
			out = append(out, tr)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

func recoveryJobName(tr *taskrun.TaskRun) string {
	if tr.State == taskrun.StateLaunching && tr.MergeRelease != nil {
		return tr.JobName
	}
	if tr.State == taskrun.StateRetrying && tr.PendingJobName != "" {
		return tr.PendingJobName
	}
	if tr.State == taskrun.StateRunning || tr.State == taskrun.StateRetrying ||
		(tr.State == taskrun.StateQueued && tr.ReviewPRURL != "") {
		return tr.JobName
	}
	return ""
}
