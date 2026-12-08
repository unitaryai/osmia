package controller

import (
	"slices"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

// recordTaskOnRun copies onto tr the parts of the task it is launched with
// that later attempts need and cannot get from elsewhere. The ticket fields
// survive a restart that empties the ticket cache; the execution mode,
// checkout ref and callback URL are not on the ticket at all, so taskForRun
// reads them back from here for every later attempt, and the callback is
// sent to the URL recorded here. Callers hold r.mu where tr is shared.
func recordTaskOnRun(tr *taskrun.TaskRun, task engine.Task) {
	tr.TicketTitle = task.Title
	tr.TicketDescription = task.Description
	tr.RepoURL = task.RepoURL
	tr.TicketLabels = slices.Clone(task.Labels)
	tr.ExecutionMode = task.ExecutionMode
	tr.CheckoutRef = task.CheckoutRef
	tr.CallbackURL = task.CallbackURL
}

// taskForRun starts the engine.Task for another attempt of an existing run:
// a retry, an engine fallback, a continuation, or the launch of a run held at
// pre-start approval. It sets the run's identity, the ticket the run works
// on, and the execution mode, checkout ref and callback URL recorded on the
// run, so a read_only run stays read_only on every attempt, still has the
// repository it reads, and still calls back. Callers add per-attempt context
// and may replace the description, for example with a corrective prompt.
//
// The ticket's title, description and labels come from the
// ticket cache when it has an entry for the run's ticket, since that holds
// the ticket as last polled, and otherwise from the copy recorded on the run
// at launch, which is all a controller has after a restart empties the
// cache. The repository recorded on the run takes precedence so attempts
// stay on the same repository. Command attempts require a recorded repository
// to select per-repository credentials. The ticket URL comes from the cache,
// which is only consulted for runs with a ticket lifecycle.
// Callers must not hold r.mu.
func (r *Reconciler) taskForRun(tr *taskrun.TaskRun) engine.Task {
	r.mu.RLock()
	defer r.mu.RUnlock()

	task := engine.Task{
		ID:            tr.TicketID,
		TicketID:      tr.TicketID,
		TaskRunID:     tr.ID,
		Title:         tr.TicketTitle,
		Description:   tr.TicketDescription,
		RepoURL:       tr.RepoURL,
		Labels:        slices.Clone(tr.TicketLabels),
		BranchPrefix:  r.branchPrefix(),
		ExecutionMode: tr.ExecutionMode,
		CheckoutRef:   tr.CheckoutRef,
		CallbackURL:   tr.CallbackURL,
	}
	// A run without a ticket lifecycle gets nothing from the cache, so its
	// task comes only from what was recorded on it.
	if cached, ok := r.cachedTicketForRunLocked(tr); ok {
		task.Title = cached.Title
		task.Description = cached.Description
		if task.RepoURL == "" && tr.CurrentEngine != command.Name {
			task.RepoURL = cached.RepoURL
		}
		task.Labels = slices.Clone(cached.Labels)
		task.TicketURL = cached.ExternalURL
	}
	return task
}

// cachedTicketForRun returns the ticket cache entry for tr's ticket. A run
// whose use case has no ticket lifecycle never has one: its TicketID is an
// ID of its own, such as a review task's request ID, which a real ticket
// may share, and reading that ticket would hand its description, repository
// and labels to a run its submitter controls. Every lookup of a run's
// ticket goes through here or cachedTicketForRunLocked. Callers must not
// hold r.mu.
func (r *Reconciler) cachedTicketForRun(tr *taskrun.TaskRun) (ticketing.Ticket, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cachedTicketForRunLocked(tr)
}

// cachedTicketForRunLocked is cachedTicketForRun for callers that hold r.mu.
func (r *Reconciler) cachedTicketForRunLocked(tr *taskrun.TaskRun) (ticketing.Ticket, bool) {
	if !r.hasTicketLifecycle(tr) {
		return ticketing.Ticket{}, false
	}
	ticket, ok := r.ticketCache[tr.TicketID]
	return ticket, ok
}
