package controller

import (
	"context"
	"sort"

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

// restoreRunningJobs re-adopts agent Jobs that were still running when the
// controller last stopped.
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
// Recovery closes claims whose Jobs are gone without updating their stories.
//
// It reports whether recovery is complete. It is not when the store or a Job
// lookup failed, which is usually a passing API error; Run then calls it
// again on later ticks until it completes, and starts no new work meanwhile. Runs already adopted are skipped
// on those passes, because adoption never replaces a tracked key.
func (r *Reconciler) restoreRunningJobs(ctx context.Context) bool {
	if r.taskRunStore == nil || r.k8sClient == nil {
		return true
	}

	r.admissionMu.Lock()
	defer r.admissionMu.Unlock()

	runs, err := r.taskRunStore.List(ctx)
	if err != nil {
		r.logger.WarnContext(ctx, "could not read task runs to restore running jobs; will try again",
			"error", err,
		)
		return false
	}

	if err := r.recoverTicketClaims(ctx, runs); err != nil {
		r.logger.WarnContext(ctx, "could not recover ticket claims; will try again", "error", err)
		return false
	}
	counts := r.adoptRunningJobs(ctx, runs)

	r.logger.InfoContext(ctx, "restored running jobs from persisted task runs",
		"restored", counts.restored,
		"job_gone", counts.jobGone,
		"skipped_tournament", counts.tournament,
		"lookup_failed", counts.failed,
	)
	return counts.failed == 0
}

// recoverTicketClaims reconciles durable admissions with Kubernetes after an
// interrupted launch. Admission is held while recovering so a restored claim
// cannot be replaced between the store read and the Job lookup.
func (r *Reconciler) recoverTicketClaims(ctx context.Context, runs []*taskrun.TaskRun) error {
	for _, tr := range runs {
		if tr.IsTerminal() || (!tr.Claimed && tr.State != taskrun.StateRunning) {
			continue
		}
		if _, launching := r.launching[tr.ID]; launching {
			r.recoverClaims.Store(true)
			continue
		}
		r.mu.RLock()
		tracked := r.taskRuns[tr.IdempotencyKey]
		r.mu.RUnlock()
		if tracked != nil && tracked.ID == tr.ID {
			continue
		}

		if err := r.recoverTicketClaim(ctx, tr); err != nil {
			return err
		}
	}
	return nil
}

func (r *Reconciler) recoverTicketClaim(ctx context.Context, tr *taskrun.TaskRun) error {
	if tr.State == taskrun.StateRetrying || tr.State == taskrun.StateFailed {
		expireTicketClaim(tr)
		return r.taskRunStore.Save(ctx, tr)
	}
	if tr.State == taskrun.StateNeedsHuman && tr.ApprovalGateType != "missing_repo_url" &&
		(tr.ApprovalGateType != "pre_start" || tr.JobName == "") {
		if r.adoptTaskRun(tr) && tr.ApprovalGateType != "pre_start" {
			metrics.ActiveJobs.Inc()
		}
		return nil
	}

	exists := false
	if tr.JobName != "" {
		var err error
		exists, err = r.jobExists(ctx, tr.JobName)
		if err != nil {
			return err
		}
	}
	if !exists {
		expireTicketClaim(tr)
		return r.taskRunStore.Save(ctx, tr)
	}
	if tr.State != taskrun.StateRunning {
		if err := tr.Transition(taskrun.StateRunning); err != nil {
			return err
		}
	}
	if tr.ConcurrencyKey == "" && r.config.Concurrency.KeyFrom != nil &&
		(tr.UseCase == "" || tr.UseCase == usecase.NameTicketing) {
		fetcher, ok := r.ticketing.(ticketing.TicketFetcher)
		if ok {
			ticketID := tr.TicketID
			if tr.ParentTicketID != "" {
				ticketID = tr.ParentTicketID
			}
			ticket, err := fetcher.FetchTicket(ctx, ticketID)
			if err != nil {
				return err
			}
			tr.ConcurrencyKey, _ = r.concurrencyKey(ctx, ticket)
		}
	}
	return r.taskRunStore.Save(ctx, tr)
}

// adoptRunningJobs re-adopts each restorable run whose Job still exists and
// starts its stream reader.
func (r *Reconciler) adoptRunningJobs(ctx context.Context, runs []*taskrun.TaskRun) jobRecoveryCounts {
	var counts jobRecoveryCounts
	for _, tr := range runningTaskRunsToRestore(runs) {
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

		exists, err := r.jobExists(ctx, tr.JobName)
		switch {
		case err != nil:
			r.logger.WarnContext(ctx, "could not check job of running task run; not restoring it",
				"task_run_id", tr.ID,
				"job", tr.JobName,
				"error", err,
			)
			counts.failed++
			continue
		case !exists:
			counts.jobGone++
			continue
		}

		if r.adoptTaskRun(tr) {
			// The gauge starts at zero in a new process; the adopted Job is
			// decremented when it finishes, like any other.
			metrics.ActiveJobs.Inc()
			r.startStreamReader(ctx, tr)
			counts.restored++
		}
	}
	return counts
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
	r.taskRuns[tr.IdempotencyKey] = tr
	if len(tr.EngineChain) > 0 {
		// Runs persisted before the chain was recorded have none, and so
		// cannot fall back to another engine if they fail.
		r.engineChains[tr.IdempotencyKey] = tr.EngineChain
	}

	if _, cached := r.ticketCache[tr.TicketID]; !cached {
		r.ticketCache[tr.TicketID] = ticketing.Ticket{
			ID:          tr.TicketID,
			Title:       tr.TicketTitle,
			Description: tr.TicketDescription,
			RepoURL:     tr.RepoURL,
		}
	}
	return true
}

// runningTaskRunsToRestore picks the persisted runs that may still have a
// live Job. The controller tracks one run per idempotency key, so the most
// recently updated run for each key is chosen first, whatever its state, and
// only then checked: it must be Running with a Job name. Choosing among
// Running runs alone could bring back a run left Running by an earlier crash
// in place of the newer run that has since finished.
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
		if tr.State == taskrun.StateRunning && tr.JobName != "" {
			out = append(out, tr)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}
