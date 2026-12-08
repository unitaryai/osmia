package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	batchv1 "k8s.io/api/batch/v1"

	"github.com/unitaryai/osmia/internal/callback"
	"github.com/unitaryai/osmia/internal/metrics"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/usecase"
)

// callbackClaim is a run whose callback this process has taken on.
type callbackClaim struct {
	// run is the live run, on which the delivery outcome is recorded.
	run *taskrun.TaskRun
	// snapshot is a copy of run taken when it was claimed. The handler reads
	// it in the background, where the live run could not be read safely.
	snapshot taskrun.TaskRun
	status   callback.Status
}

// WithCallbackHandler sets the result handler registered on every use case
// for runs that carry a callback URL. Without one, such a run's callback is
// recorded as not sent.
func WithCallbackHandler(h usecase.ResultHandler) ReconcilerOption {
	return func(r *Reconciler) { r.callbackHandler = h }
}

// recordJobFailureReason notes whether a failed Job was stopped at its
// active deadline, so the run's callback can report it as timed out rather
// than failed.
func (r *Reconciler) recordJobFailureReason(tr *taskrun.TaskRun, conditionReason string) {
	r.mu.Lock()
	tr.DeadlineExceeded = conditionReason == batchv1.JobReasonDeadlineExceeded
	r.mu.Unlock()
}

// trackRun records tr as the tracked run for key, keeping any unclaimed
// completion callback for the run it replaces. Callers hold r.mu.
func (r *Reconciler) trackRun(key string, tr *taskrun.TaskRun) {
	if old, ok := r.taskRuns[key]; ok && old != tr && old.State != taskrun.StateFailed && awaitsCallback(old) {
		r.endedRuns = append(r.endedRuns, old)
	}
	r.taskRuns[key] = tr
}

// saveFailedRun makes a failure eligible for a callback once the store accepts it.
func (r *Reconciler) saveFailedRun(ctx context.Context, tr *taskrun.TaskRun) error {
	if err := r.saveTerminalRun(ctx, tr); err != nil {
		return err
	}
	r.queueFailedCallback(tr)
	return nil
}

func (r *Reconciler) queueFailedCallback(tr *taskrun.TaskRun) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if awaitsCallback(tr) {
		r.endedRuns = append(r.endedRuns, tr)
	}
}

// awaitsCallback reports whether tr has ended, carries a callback URL and
// has no callback record yet.
func awaitsCallback(tr *taskrun.TaskRun) bool {
	if tr.Shadow || tr.PendingMissingJobReport || tr.CallbackURL == "" || tr.Callback != nil {
		return false
	}
	_, ended := callback.EndedStatus(tr)
	return ended
}

// runCallbacks starts the callbacks of runs that have ended, and resumes
// the stored ones if an earlier attempt to read them failed. It runs at the
// end of each reconcile pass.
func (r *Reconciler) runCallbacks(ctx context.Context) {
	if !r.callbacksResumed {
		r.callbacksResumed = r.resumeRunCallbacks(ctx)
	}
	r.dispatchRunCallbacks(ctx)
}

// dispatchRunCallbacks claims callbacks for completed runs and saved failures
// under r.mu so later passes cannot claim them again. Delivery runs in the
// background so a slow receiver never holds up the reconcile loop.
func (r *Reconciler) dispatchRunCallbacks(ctx context.Context) {
	if r.config.Shadow {
		return
	}
	r.mu.Lock()
	runs := make([]*taskrun.TaskRun, 0, len(r.taskRuns)+len(r.endedRuns))
	for _, tr := range r.taskRuns {
		if tr.State != taskrun.StateFailed {
			runs = append(runs, tr)
		}
	}
	runs = append(runs, r.endedRuns...)
	r.endedRuns = nil
	claims := r.claimCallbacksLocked(runs, callbackNotTaken)
	r.mu.Unlock()

	r.startCallbacks(ctx, claims)
}

// resumeRunCallbacks sends again every stored callback that a previous
// process took on but did not finish, and any it never took on. Those runs
// ended before this process started, so they are not tracked and
// dispatchRunCallbacks would never see them. A receiver may therefore get a
// callback twice when the controller stopped mid-delivery; it can tell by the
// task run ID. Runs this process tracks, or whose callback it is delivering,
// are left alone: their stored copy can be stale. It reports false when the
// store could not be read, so the caller can try again.
func (r *Reconciler) resumeRunCallbacks(ctx context.Context) bool {
	if r.config.Shadow || r.taskRunStore == nil {
		return true
	}
	// A delivery may finish while List is reading its pending record.
	r.mu.Lock()
	ownedBeforeRead := r.callbackRunIDsLocked()
	r.mu.Unlock()
	stored, err := r.taskRunStore.List(ctx)
	if err != nil {
		r.logger.ErrorContext(ctx, "could not read task runs to resume their callbacks; will retry", "error", err)
		return false
	}

	r.mu.Lock()
	ownedHere := r.callbackRunIDsLocked()
	runs := make([]*taskrun.TaskRun, 0, len(stored))
	for _, tr := range stored {
		if _, owned := ownedBeforeRead[tr.ID]; owned {
			continue
		}
		if _, owned := ownedHere[tr.ID]; !owned {
			runs = append(runs, tr)
		}
	}
	claims := r.claimCallbacksLocked(runs, callbackUnfinished)
	r.mu.Unlock()

	r.startCallbacks(ctx, claims)
	return true
}

// callbackRunIDsLocked returns the IDs of the runs whose callback this
// process owns: those it tracks, has queued or is delivering. Callers hold r.mu.
func (r *Reconciler) callbackRunIDsLocked() map[string]struct{} {
	ids := make(map[string]struct{}, len(r.taskRuns)+len(r.endedRuns)+len(r.callbacksActive))
	for _, tr := range r.taskRuns {
		ids[tr.ID] = struct{}{}
	}
	for _, tr := range r.endedRuns {
		ids[tr.ID] = struct{}{}
	}
	for id := range r.callbacksActive {
		ids[id] = struct{}{}
	}
	return ids
}

// waitForCallbacks blocks until every callback delivery started so far has
// finished. Run calls it before returning.
func (r *Reconciler) waitForCallbacks() {
	r.callbacksInFlight.Wait()
}

// claimCallbacksLocked claims runs' callbacks with claimCallbacks and marks
// each claimed run as being delivered by this process. Callers hold r.mu.
func (r *Reconciler) claimCallbacksLocked(runs []*taskrun.TaskRun, eligible func(*taskrun.CallbackDelivery) bool) []callbackClaim {
	claims := claimCallbacks(runs, eligible)
	for _, claim := range claims {
		r.callbacksActive[claim.snapshot.ID] = struct{}{}
	}
	return claims
}

// claimCallbacks marks as pending, and returns, the runs among runs that
// have ended, carry a callback URL, and whose callback record eligible
// accepts. Callers hold r.mu.
func claimCallbacks(runs []*taskrun.TaskRun, eligible func(*taskrun.CallbackDelivery) bool) []callbackClaim {
	var claims []callbackClaim
	now := time.Now()
	for _, tr := range runs {
		if tr.Shadow || tr.PendingMissingJobReport || tr.CallbackURL == "" || !eligible(tr.Callback) {
			continue
		}
		status, ended := callback.EndedStatus(tr)
		if !ended {
			continue
		}
		tr.Callback = &taskrun.CallbackDelivery{
			Status:    string(status),
			Outcome:   taskrun.CallbackPending,
			UpdatedAt: now,
		}
		claims = append(claims, callbackClaim{run: tr, snapshot: *tr, status: status})
	}
	return claims
}

// callbackNotTaken accepts a run whose callback no process has taken on.
func callbackNotTaken(record *taskrun.CallbackDelivery) bool {
	return record == nil
}

// callbackUnfinished accepts a run whose callback has not been taken on, or
// was taken on and never finished.
func callbackUnfinished(record *taskrun.CallbackDelivery) bool {
	return record == nil || record.Outcome == taskrun.CallbackPending
}

// startCallbacks saves each claimed run, so the claim outlives this
// process, and delivers its callback in the background.
func (r *Reconciler) startCallbacks(ctx context.Context, claims []callbackClaim) {
	for _, claim := range claims {
		_ = r.saveTerminalRun(ctx, &claim.snapshot)
		r.callbacksInFlight.Add(1)
		go r.deliverCallback(claim)
	}
}

// deliverCallback sends one run's callback and records how it went. It uses
// the controller's lifetime context, not the reconcile pass's, so delivery
// can outlast the pass that started it.
func (r *Reconciler) deliverCallback(claim callbackClaim) {
	defer r.callbacksInFlight.Done()
	defer r.releaseCallback(claim.snapshot.ID)
	ctx := r.backgroundContext()
	err := r.sendCallback(ctx, claim)
	r.recordCallbackOutcome(ctx, claim, err)
}

// releaseCallback notes that this process is no longer delivering the
// callback of the run with the given ID.
func (r *Reconciler) releaseCallback(runID string) {
	r.mu.Lock()
	delete(r.callbacksActive, runID)
	r.mu.Unlock()
}

// sendCallback calls the callback handler registered on the run's use case:
// OnSuccess for a run that succeeded, OnFailure otherwise.
func (r *Reconciler) sendCallback(ctx context.Context, claim callbackClaim) error {
	handler := r.callbackHandlerFor(&claim.snapshot)
	if handler == nil {
		return fmt.Errorf("%w: callbacks are not configured", callback.ErrNotSent)
	}
	if claim.status == callback.StatusSucceeded {
		return handler.OnSuccess(ctx, &claim.snapshot, claim.snapshot.Result)
	}
	return handler.OnFailure(ctx, &claim.snapshot, claim.snapshot.FailureReason)
}

// callbackHandlerFor returns the callback handler of tr's use case, or nil.
func (r *Reconciler) callbackHandlerFor(tr *taskrun.TaskRun) usecase.ResultHandler {
	if r.useCases == nil {
		return nil
	}
	def, ok := r.useCases.Get(useCaseFor(tr))
	if !ok {
		return nil
	}
	return def.Callback
}

// recordCallbackOutcome records on the run, saves and counts how its
// callback delivery finished. A delivery that ends while the controller is
// stopping stays pending, so the next process sends it again; the receiver
// may then see it twice and discards the repeat by task run ID. The run's own
// state is never changed: a callback that fails does not fail the run.
func (r *Reconciler) recordCallbackOutcome(ctx context.Context, claim callbackClaim, err error) {
	// Any end of the controller's context, cancelled or past a deadline,
	// means it is stopping; a delivery cut short then stays pending.
	if ctx.Err() != nil {
		r.logger.WarnContext(ctx, "callback interrupted by shutdown; it will be sent again on restart",
			"task_run_id", claim.snapshot.ID,
		)
		return
	}

	outcome := callbackOutcomeOf(err)
	record := &taskrun.CallbackDelivery{
		Status:    string(claim.status),
		Outcome:   outcome,
		UpdatedAt: time.Now(),
	}
	if err != nil {
		record.Error = err.Error()
	}
	r.mu.Lock()
	claim.run.Callback = record
	r.mu.Unlock()

	claim.snapshot.Callback = record
	r.terminalMu.Lock()
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	_ = r.saveTerminalRunLocked(saveCtx, &claim.snapshot)
	cancel()
	r.terminalMu.Unlock()
	metrics.CallbackDeliveriesTotal.WithLabelValues(string(outcome)).Inc()
	r.logCallbackOutcome(ctx, claim, record)
}

func callbackOutcomeOf(err error) taskrun.CallbackOutcome {
	switch {
	case err == nil:
		return taskrun.CallbackDelivered
	case errors.Is(err, callback.ErrNotSent):
		return taskrun.CallbackNotSent
	default:
		return taskrun.CallbackFailed
	}
}

func (r *Reconciler) logCallbackOutcome(ctx context.Context, claim callbackClaim, record *taskrun.CallbackDelivery) {
	fields := []any{
		"task_run_id", claim.snapshot.ID,
		"ticket_id", claim.snapshot.TicketID,
		"status", record.Status,
		"outcome", record.Outcome,
	}
	if record.Outcome == taskrun.CallbackDelivered {
		r.logger.InfoContext(ctx, "callback delivered", fields...)
		return
	}
	r.logger.ErrorContext(ctx, "callback not delivered", append(fields, "error", record.Error)...)
}
