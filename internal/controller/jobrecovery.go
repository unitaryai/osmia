package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/unitaryai/osmia/internal/metrics"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/usecase"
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
	return recovered
}

// restoreRunningJobs re-adopts existing Jobs and settles abandoned claims.
// It reports whether recovery is complete so Run can retry transient errors.
func (r *Reconciler) restoreRunningJobs(ctx context.Context) bool {
	if r.taskRunStore == nil || r.k8sClient == nil {
		return true
	}

	// Let any active admission finish, then keep new work paused while
	// recovery checks Jobs and tickets without holding admissionMu.
	r.admissionMu.Lock()
	r.jobsRecovered.Store(false)
	r.admissionMu.Unlock()

	if err := r.retryTerminalSaves(ctx); err != nil {
		r.logger.WarnContext(ctx, "could not recover terminal task runs", "error", err)
		return false
	}

	r.shadowDispatchMu.Lock()
	defer r.shadowDispatchMu.Unlock()

	// A stored claim may still belong to a launch in this process.
	r.claimMu.Lock()
	runs, err := r.taskRunStore.List(ctx)
	launching := maps.Clone(r.launching)
	r.claimMu.Unlock()
	if err != nil {
		r.logger.WarnContext(ctx, "could not read task runs to restore running jobs; will try again",
			"error", err,
		)
		return false
	}

	counts := r.adoptRunningJobs(ctx, runs, launching)
	r.retryMissingJobReports(ctx, runs)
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
		} else if run.IsTerminal() && run.PendingStartComment {
			r.mu.RLock()
			tracked := r.taskRuns[run.IdempotencyKey]
			if tracked != nil && tracked.ID == run.ID {
				run = tracked
			}
			r.mu.RUnlock()
			r.retryMarkInProgress(ctx, run)
		} else if run.MergeVerificationURL != "" {
			r.adoptTaskRun(run)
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
		if tr.PendingJobName != "" && !r.liveJobDrained(ctx, tr, tr.PendingJobName) {
			return false
		}
		if tr.JobName != tr.PendingJobName && !r.liveJobDrained(ctx, tr, tr.JobName) {
			return false
		}
	}
	return true
}

func (r *Reconciler) liveJobDrained(ctx context.Context, tr *taskrun.TaskRun, jobName string) bool {
	if jobName == "" {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, jobLookupTimeout)
	defer cancel()
	job, err := r.taskRunJob(ctx, jobName)
	if err != nil {
		r.logger.WarnContext(ctx, "could not check live job before shadow admission; will retry", "job", jobName, "error", err)
		return false
	}
	if job == nil {
		switch {
		case jobName == tr.PendingJobName:
			return time.Since(tr.JobCreateDeadline) >= jobCreateSettleWindow
		case tr.State == taskrun.StateQueued && tr.ReviewSubmissionStarted && tr.ReviewLaunchDeadline != nil:
			return time.Now().After(tr.ReviewLaunchDeadline.Add(reviewCreateRecoveryGrace))
		case tr.State == taskrun.StateLaunching && tr.MergeRelease != nil:
			return !r.mergeReleaseClock.Now().Before(tr.MergeRelease.ClaimedAt.Add(mergeReleaseClaimTimeout))
		}
		return true
	}
	if !jobFinished(job) {
		r.logger.InfoContext(ctx, "waiting for live job before admitting shadow work", "job", jobName)
		return false
	}
	return true
}

// adoptRunningJobs re-adopts each restorable run whose Job still exists and
// starts its stream reader.
func (r *Reconciler) adoptRunningJobs(ctx context.Context, runs []*taskrun.TaskRun, launching map[string]struct{}) jobRecoveryCounts {
	var counts jobRecoveryCounts
	var approvals []*taskrun.TaskRun
	for _, tr := range runningTaskRunsToRestore(runs) {
		if tr.MergeRelease != nil || tr.MergeVerificationURL != "" || (r.config.Shadow && !tr.Shadow) {
			continue
		}
		if _, inFlight := launching[tr.ID]; inFlight {
			r.recoverClaims.Store(true)
			continue
		}
		r.mu.RLock()
		blocked := recoveryBlocked(r.taskRuns[tr.IdempotencyKey], tr)
		r.mu.RUnlock()
		if blocked {
			continue
		}
		if tr.Shadow {
			restored, gone, err := r.restoreShadowJob(ctx, tr)
			switch {
			case err != nil:
				r.logger.WarnContext(ctx, "could not recover shadow job", "task_run_id", tr.ID, "error", err)
				counts.failed++
			case gone:
				counts.jobGone++
			case restored:
				counts.restored++
			}
			continue
		}
		if tr.State == taskrun.StateQueued && tr.ReviewPRURL != "" && tr.JobName != "" {
			if err := r.recoverReviewClaim(ctx, tr); err != nil {
				r.logger.WarnContext(ctx, "could not recover review claim", "task_run_id", tr.ID, "error", err)
				counts.failed++
			}
			continue
		}
		if tr.State == taskrun.StateNeedsHuman && tr.ApprovalGateType != "missing_repo_url" && recoveryJobName(tr) == "" {
			approvals = append(approvals, tr)
			continue
		}
		if err := r.recoverTaskRun(ctx, tr, &counts); err != nil {
			r.logger.WarnContext(ctx, "could not recover task run", "task_run_id", tr.ID, "error", err)
			counts.failed++
		}
	}
	// Live Jobs must have their keys backfilled before an approval can claim one.
	if counts.failed == 0 {
		for _, tr := range approvals {
			if err := r.recoverApproval(ctx, tr); err != nil {
				r.logger.WarnContext(ctx, "could not recover approval", "task_run_id", tr.ID, "error", err)
				counts.failed++
			}
		}
	}
	return counts
}

func (r *Reconciler) recoverTaskRun(ctx context.Context, tr *taskrun.TaskRun, counts *jobRecoveryCounts) error {
	jobName := recoveryJobName(tr)

	var job *batchv1.Job
	if jobName != "" {
		var waiting bool
		var err error
		job, waiting, err = r.lookupPendingJob(ctx, tr, jobName)
		if err != nil {
			return err
		}
		if waiting {
			if tr.TournamentID != "" {
				r.trackUncoordinatedTournamentJob(tr.ID, false)
			}
			r.recoverClaims.Store(true)
			if tr.ConcurrencyKey == "" && r.config.Concurrency.KeyFrom != nil {
				if err := r.backfillConcurrencyKey(ctx, tr); err != nil {
					return err
				}
				return r.taskRunStore.Save(ctx, tr)
			}
			return nil
		}
	}
	if job == nil {
		counts.jobGone++
		if tr.State == taskrun.StateRetrying {
			return r.settleMissingRelaunch(ctx, tr)
		}
		if tr.State == taskrun.StateRunning && tr.ReviewPRURL != "" {
			return r.retireMissingReviewJob(ctx, tr)
		}
		if tr.WatchdogTerminationReason != "" {
			if err := r.backfillConcurrencyKey(ctx, tr); err != nil {
				return err
			}
			if r.adoptTaskRun(tr) {
				r.finishWatchdogTermination(ctx, tr, tr.WatchdogTerminationReason)
			}
			return nil
		}
		if tr.ParentTicketID != "" && tr.State == taskrun.StateQueued {
			// The name was written before Create. No Job was found to adopt.
			tr.JobName = ""
		}
		missingJob := tr.State == taskrun.StateRunning || jobName != ""
		saved := *tr
		expireTicketClaim(&saved)
		if missingJob {
			r.recordMissingJob(ctx, &saved, jobName, "job no longer exists")
		}
		r.releaseUncoordinatedTournamentJob(tr.ID)
		if err := r.saveFailedRun(ctx, &saved); err != nil {
			return err
		}
		*tr = saved
		return nil
	}
	if tr.TournamentID != "" {
		if !jobFinished(job) {
			r.trackUncoordinatedTournamentJob(tr.ID, true)
			counts.tournament++
			return nil
		}
		expireTicketClaim(tr)
		if err := r.taskRunStore.Save(ctx, tr); err != nil {
			return err
		}
		r.releaseUncoordinatedTournamentJob(tr.ID)
		return nil
	}

	if err := r.confirmRecoveredJob(ctx, tr, job); err != nil {
		return err
	}
	if err := r.backfillConcurrencyKey(ctx, tr); err != nil {
		return err
	}
	if err := r.taskRunStore.Save(ctx, tr); err != nil {
		return err
	}
	if r.adoptTaskRun(tr) {
		counts.restored++
	}
	return nil
}

func (r *Reconciler) trackUncoordinatedTournamentJob(id string, confirmed bool) {
	r.mu.Lock()
	if r.uncoordinatedTournamentJobs == nil {
		r.uncoordinatedTournamentJobs = make(map[string]bool)
	}
	wasConfirmed := r.uncoordinatedTournamentJobs[id]
	r.uncoordinatedTournamentJobs[id] = wasConfirmed || confirmed
	if confirmed && !wasConfirmed {
		metrics.ActiveJobs.Inc()
	}
	r.mu.Unlock()
	r.recoverClaims.Store(true)
}

func (r *Reconciler) releaseUncoordinatedTournamentJob(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.uncoordinatedTournamentJobs[id] {
		metrics.ActiveJobs.Dec()
	}
	delete(r.uncoordinatedTournamentJobs, id)
}

func (r *Reconciler) checkUnconfirmedJob(ctx context.Context, tr *taskrun.TaskRun, name string) {
	job, waiting, err := r.lookupPendingJob(ctx, tr, name)
	if err != nil {
		r.logger.WarnContext(ctx, "will retry checking job", "job", name, "error", err)
		return
	}
	if waiting {
		return
	}
	if job == nil {
		if tr.State == taskrun.StateRetrying {
			_ = r.settleMissingRelaunch(ctx, tr)
		} else {
			r.mu.Lock()
			tr.FailureReason = "job could not be started"
			expireTicketClaim(tr)
			saved := *tr
			r.mu.Unlock()
			r.recordMissingJob(ctx, &saved, name, saved.FailureReason)
			r.saveExpiredClaim(ctx, &saved)
			if saved.PendingMissingJobReport {
				r.recoverClaims.Store(true)
			}
		}
		return
	}
	countJob := tr.State != taskrun.StateRetrying || tr.ApprovalGateType == "continuation"
	if err := r.confirmRecoveredJob(ctx, tr, job); err != nil {
		r.logger.ErrorContext(ctx, "failed to adopt job", "job", name, "error", err)
		return
	}
	r.saveTaskRunOrLog(ctx, tr)
	if countJob {
		metrics.ActiveJobs.Inc()
	}
	if r.engineEmitsStream(tr.CurrentEngine) {
		r.startStreamReader(ctx, tr)
	}
}

func (r *Reconciler) recordMissingJob(ctx context.Context, tr *taskrun.TaskRun, jobName, reason string) {
	tr.FailureReason = reason
	tr.PendingMissingJobReport = tr.Claimed && tr.TournamentID == "" && r.hasRecoveryHandback(tr)
	r.logger.WarnContext(ctx, "expired task run claim because its job was missing",
		"task_run_id", tr.ID, "ticket_id", tr.TicketID, "job", jobName, "reason", tr.FailureReason)
}

func (r *Reconciler) hasRecoveryHandback(tr *taskrun.TaskRun) bool {
	return useCaseFor(tr) != usecase.NameIncidentTriage && r.hasTicketLifecycle(tr)
}

func (r *Reconciler) retryMissingJobReports(ctx context.Context, runs []*taskrun.TaskRun) {
	if r.config.Shadow || r.ticketing == nil {
		return
	}
	latest := make(map[string]*taskrun.TaskRun)
	for _, tr := range runs {
		if tr.Shadow || tr.MergeRelease != nil || !r.hasRecoveryHandback(tr) ||
			(!tr.Claimed && !tr.PendingMissingJobReport) {
			continue
		}
		ticketID := tr.TicketID
		prev := latest[ticketID]
		if prev == nil || tr.CreatedAt.After(prev.CreatedAt) ||
			(tr.CreatedAt.Equal(prev.CreatedAt) && tr.ID > prev.ID) {
			latest[ticketID] = tr
		}
	}
	for _, tr := range runs {
		if tr.Shadow || !tr.PendingMissingJobReport {
			continue
		}
		ticketID := tr.TicketID
		// A newer claim owns any subsequent status changes for this story.
		if latest[ticketID] == tr {
			reported, err := r.reportMissingJob(ctx, tr)
			if err != nil {
				r.logger.WarnContext(ctx, "will retry reporting missing job", "ticket_id", ticketID, "error", err)
				r.recoverClaims.Store(true)
				continue
			}
			if reported && tr.NotificationThreadRef != "" {
				notifyCtx, cancel := context.WithTimeout(ctx, recoveredStatusUpdateTimeout)
				updated := r.updateNotificationStatus(notifyCtx, tr.NotificationThreadRef, fmt.Sprintf("❌ *Osmia failed:* %s", ticketID))
				cancel()
				if !updated {
					r.recoverClaims.Store(true)
					continue
				}
			}
		}
		saved := *tr
		saved.PendingMissingJobReport = false
		if err := r.taskRunStore.Save(ctx, &saved); err != nil {
			r.logger.WarnContext(ctx, "will retry saving missing job report", "task_run_id", tr.ID, "error", err)
			r.recoverClaims.Store(true)
			continue
		}
		r.queueFailedCallback(&saved)
	}
}

func (r *Reconciler) reportMissingJob(ctx context.Context, tr *taskrun.TaskRun) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, recoveredStatusUpdateTimeout)
	defer cancel()
	ticketID := tr.TicketID
	var err error
	if backend, ok := r.ticketing.(ticketing.RunFailureMarker); ok {
		err = backend.MarkRunFailed(ctx, ticketID, tr.ID, tr.FailureReason)
	} else {
		err = r.ticketing.MarkFailed(ctx, ticketID, tr.FailureReason)
	}
	if errors.Is(err, ticketing.HTTPStatusError(http.StatusNotFound)) {
		if fetcher, ok := r.ticketing.(ticketing.TicketFetcher); ok {
			// A handback can also get a 404 from an endpoint other than the story.
			_, fetchErr := fetcher.FetchTicket(ctx, ticketID)
			if !isPermanentTicketError(fetchErr) {
				return false, err
			}
		}
	}
	if isPermanentTicketError(err) {
		r.logger.WarnContext(ctx, "could not hand back failed ticket", "ticket_id", ticketID, "error", err)
		return false, nil
	}
	return err == nil, err
}

func isPermanentTicketError(err error) bool {
	return errors.Is(err, ticketing.ErrInvalidTicketID) ||
		errors.Is(err, ticketing.HTTPStatusError(http.StatusForbidden)) ||
		errors.Is(err, ticketing.HTTPStatusError(http.StatusNotFound))
}

func (r *Reconciler) settleMissingRelaunch(ctx context.Context, tr *taskrun.TaskRun) error {
	r.mu.Lock()
	tr.ClearPendingJob()
	tr.PendingMissingJobReport = r.ticketing != nil && r.hasRecoveryHandback(tr)
	pendingReport := tr.PendingMissingJobReport
	r.mu.Unlock()
	err := r.failIfRelaunchDidNotStart(ctx, tr, "replacement job")
	if pendingReport {
		r.recoverClaims.Store(true)
	}
	return err
}

func unconfirmedInitialStory(tr *taskrun.TaskRun) bool {
	return tr.PendingJobName != "" && tr.State != taskrun.StateRetrying &&
		tr.ParentTicketID == "" && tr.ReviewPRURL == "" && tr.TournamentID == "" &&
		(tr.UseCase == "" || tr.UseCase == usecase.NameTicketing)
}

func (r *Reconciler) confirmRecoveredJob(ctx context.Context, tr *taskrun.TaskRun, job *batchv1.Job) error {
	if tr.State == taskrun.StateRetrying && tr.PendingJobName != "" {
		return r.markRelaunchRunning(tr, job.Name)
	}

	var progressPending, commentPending bool
	if unconfirmedInitialStory(tr) {
		progressPending, commentPending = r.updateStoryProgress(ctx, tr, false)
	}

	r.mu.Lock()
	if tr.State != taskrun.StateRunning {
		// A Retrying row without a pending name is reprocessed from its failed Job.
		if err := tr.Transition(taskrun.StateRunning); err != nil {
			r.mu.Unlock()
			return err
		}
	}
	needsSecretOwner := tr.PendingJobName != ""
	tr.JobName = job.Name
	tr.ClearPendingJob()
	tr.PendingMarkInProgress = tr.PendingMarkInProgress || progressPending
	tr.PendingStartComment = tr.PendingStartComment || commentPending
	r.mu.Unlock()

	if needsSecretOwner {
		if err := r.setTaskSecretOwner(ctx, tr.ID, job); err != nil && !apierrors.IsNotFound(err) {
			r.logger.WarnContext(ctx, "failed to set recovered job as owner of task secret", "task_run_id", tr.ID, "error", err)
		}
	}
	return nil
}

// recoveredStatusUpdateTimeout bounds one status update so a stalled ticket
// backend cannot hold up startup recovery or the Job poll.
var recoveredStatusUpdateTimeout = 10 * time.Second

// updateStoryProgress reports which parts of the update are still due.
func (r *Reconciler) updateStoryProgress(ctx context.Context, tr *taskrun.TaskRun, commentOnly bool) (pending, commentPending bool) {
	ctx, cancel := context.WithTimeout(ctx, recoveredStatusUpdateTimeout)
	defer cancel()
	var err error
	if commentOnly {
		backend, ok := r.ticketing.(ticketing.RunStartCommenter)
		if !ok {
			return false, false
		}
		err = backend.RetryRunStartComment(ctx, tr.TicketID, tr.ID)
	} else {
		err = r.markRunInProgress(ctx, tr)
	}
	if err == nil {
		return false, false
	}
	if errors.Is(err, ticketing.HTTPStatusError(http.StatusNotFound)) {
		r.logger.WarnContext(ctx, "ticket not found while marking run in progress", "ticket_id", tr.TicketID, "error", err)
		return false, false
	}
	r.logger.WarnContext(ctx, "will retry marking run in progress", "ticket_id", tr.TicketID, "error", err)
	commentPending = commentOnly || errors.Is(err, ticketing.ErrRunStartCommentPending)
	return !commentOnly && (!commentPending || errors.Is(err, ticketing.ErrRunStatusPending)), commentPending
}

func (r *Reconciler) retryMarkInProgress(ctx context.Context, tr *taskrun.TaskRun) {
	r.ticketProgressMu.Lock()
	defer r.ticketProgressMu.Unlock()
	r.mu.RLock()
	currentPending, currentComment, terminal := tr.PendingMarkInProgress, tr.PendingStartComment, tr.IsTerminal()
	r.mu.RUnlock()
	retryStatus := currentPending && !terminal
	if !retryStatus && !currentComment {
		return
	}
	pending, commentPending := r.updateStoryProgress(ctx, tr, !retryStatus)
	if pending == currentPending && commentPending == currentComment {
		if terminal {
			r.recoverClaims.Store(true)
		}
		return
	}
	r.saveStoryProgress(ctx, tr, pending, commentPending)
}

func (r *Reconciler) saveStoryProgress(ctx context.Context, tr *taskrun.TaskRun, pending, commentPending bool) {
	ctx, cancel := context.WithTimeout(ctx, recoveredStatusUpdateTimeout)
	defer cancel()
	// Serialise with terminal saves so an older progress snapshot cannot
	// overwrite a terminal record.
	r.terminalMu.Lock()
	defer r.terminalMu.Unlock()
	r.mu.RLock()
	state, terminal := tr.State, tr.IsTerminal()
	r.mu.RUnlock()
	if terminal {
		pending = false
	}
	if _, unsaved := r.terminalSaves[tr.ID]; unsaved {
		r.recoverClaims.Store(true)
		return
	}
	saved, err := r.taskRunStore.UpdateIfState(ctx, tr.ID, state, func(run *taskrun.TaskRun) (bool, error) {
		run.PendingMarkInProgress = pending
		run.PendingStartComment = commentPending
		return true, nil
	})
	if err != nil {
		r.logger.ErrorContext(ctx, "failed to save ticket progress update", "task_run_id", tr.ID, "error", err)
		if terminal {
			r.recoverClaims.Store(true)
		}
		return
	}
	if saved.State != state {
		return
	}
	r.mu.Lock()
	tr.PendingMarkInProgress = pending
	tr.PendingStartComment = commentPending
	r.mu.Unlock()
}

func (r *Reconciler) recoverApproval(ctx context.Context, tr *taskrun.TaskRun) error {
	if err := r.backfillConcurrencyKey(ctx, tr); err != nil {
		return err
	}
	if r.config.Concurrency.KeyFrom != nil && tr.ConcurrencyKey == "" {
		expireTicketClaim(tr)
		return r.taskRunStore.Save(ctx, tr)
	}
	claimed, err := r.taskRunStore.Claim(ctx, tr, r.maxConcurrentJobs())
	if err != nil {
		return err
	}
	if !claimed {
		r.recoverClaims.Store(true)
		return r.taskRunStore.Save(ctx, tr)
	}
	r.adoptTaskRun(tr)
	return nil
}

func jobFinished(job *batchv1.Job) bool {
	for _, condition := range job.Status.Conditions {
		if condition.Status == corev1.ConditionTrue &&
			(condition.Type == batchv1.JobComplete || condition.Type == batchv1.JobFailed) {
			return true
		}
	}
	return false
}

func (r *Reconciler) backfillConcurrencyKey(ctx context.Context, tr *taskrun.TaskRun) error {
	key, err := r.lookupConcurrencyKey(ctx, tr)
	if isPermanentTicketError(err) {
		return nil
	}
	if err != nil {
		return err
	}
	tr.ConcurrencyKey = key
	return nil
}

func (r *Reconciler) lookupConcurrencyKey(ctx context.Context, tr *taskrun.TaskRun) (string, error) {
	if tr.ConcurrencyKey != "" || r.config.Concurrency.KeyFrom == nil ||
		(tr.UseCase != "" && tr.UseCase != usecase.NameTicketing) {
		return tr.ConcurrencyKey, nil
	}
	fetcher, ok := r.ticketing.(ticketing.TicketFetcher)
	if !ok {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, recoveredStatusUpdateTimeout)
	defer cancel()
	ticket, err := fetcher.FetchTicket(ctx, cmp.Or(tr.ParentTicketID, tr.TicketID))
	if err != nil {
		return "", err
	}
	key, _ := r.concurrencyKey(ctx, ticket)
	return key, nil
}

func (r *Reconciler) backfillStoredConcurrencyKey(ctx context.Context, tr *taskrun.TaskRun) (*taskrun.TaskRun, error) {
	if tr.ConcurrencyKey != "" {
		return tr, nil
	}
	key, err := r.lookupConcurrencyKey(ctx, tr)
	if err != nil {
		return tr, err
	}
	if key == "" {
		return tr, nil
	}
	return r.taskRunStore.UpdateIfState(ctx, tr.ID, tr.State, func(run *taskrun.TaskRun) (bool, error) {
		if run.ConcurrencyKey != "" {
			return false, nil
		}
		run.ConcurrencyKey = key
		return true, nil
	})
}

// taskRunJob returns nil when Kubernetes confirms the Job is gone.
func (r *Reconciler) taskRunJob(ctx context.Context, name string) (*batchv1.Job, error) {
	job, err := r.k8sClient.BatchV1().Jobs(r.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return job, err
}

// adoptTaskRun restores tracking unless the key already holds this run or an active run.
func (r *Reconciler) adoptTaskRun(tr *taskrun.TaskRun) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if recoveryBlocked(r.taskRuns[tr.IdempotencyKey], tr) {
		return false
	}
	if tr.MergeRelease != nil || tr.MergeVerificationURL != "" {
		snapshot := *tr
		tr = &snapshot
	}
	r.trackRun(tr.IdempotencyKey, tr)
	delete(r.engineChains, tr.IdempotencyKey)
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
	if tr.State == taskrun.StateRunning || (tr.State == taskrun.StateNeedsHuman && tr.ApprovalGateType == "pre_merge") {
		metrics.ActiveJobs.Inc()
	}
	if tr.State == taskrun.StateRunning && tr.MergeVerificationURL == "" && tr.WatchdogTerminationReason == "" {
		if format, ok := r.streamFormatFor(tr.CurrentEngine); ok {
			r.startStreamReaderLocked(tr, format)
		}
	}
	return true
}

func (r *Reconciler) jobExists(ctx context.Context, jobName string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, jobLookupTimeout)
	defer cancel()
	job, err := r.taskRunJob(ctx, jobName)
	return job != nil, err
}

func recoveryBlocked(tracked, recovered *taskrun.TaskRun) bool {
	return tracked != nil && (tracked.ID == recovered.ID || !tracked.IsTerminal())
}

// runningTaskRunsToRestore selects unsettled runs by latest update per key.
// Superseded tournament runs can still occupy capacity.
func runningTaskRunsToRestore(runs []*taskrun.TaskRun) []*taskrun.TaskRun {
	latest := make(map[string]*taskrun.TaskRun)
	for _, tr := range runs {
		prev := latest[tr.IdempotencyKey]
		if prev != nil && (tr.UpdatedAt.Before(prev.UpdatedAt) ||
			(tr.UpdatedAt.Equal(prev.UpdatedAt) && tr.ID < prev.ID)) {
			continue
		}
		latest[tr.IdempotencyKey] = tr
	}

	out := make([]*taskrun.TaskRun, 0, len(latest))
	for _, tr := range runs {
		if tr != latest[tr.IdempotencyKey] && tr.TournamentID == "" {
			continue
		}
		if !tr.IsTerminal() && (tr.Claimed || recoveryJobName(tr) != "" || tr.State == taskrun.StateReserved || tr.State == taskrun.StateRunning || tr.State == taskrun.StateRetrying || tr.State == taskrun.StateNeedsHuman) {
			out = append(out, tr)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

func recoveryJobName(tr *taskrun.TaskRun) string {
	if tr.PendingJobName != "" {
		return tr.PendingJobName
	}
	switch tr.State {
	case taskrun.StateLaunching, taskrun.StateRunning, taskrun.StateQueued, taskrun.StateRetrying:
		return tr.JobName
	case taskrun.StateNeedsHuman:
		if tr.ApprovalGateType == "pre_start" {
			return tr.JobName
		}
		return ""
	default:
		return ""
	}
}
