package controller

import (
	"slices"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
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
// The ticket's title, description, repository URL and labels come from the
// ticket cache when it has an entry for the run's ticket, since that holds
// the ticket as last polled, and otherwise from the copy recorded on the run
// at launch, which is all a controller has after a restart empties the
// cache. The ticket URL is not recorded on the run, so it is only set from
// the cache. A run whose use case has no ticket lifecycle never reads the
// cache. Callers must not hold r.mu.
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
	// Only a run that works on a ticket reads the ticket cache. Any other
	// run's TicketID is an ID of its own, such as a review task's request
	// ID, which a ticket may happen to share, so its task comes only from
	// what was recorded on it.
	if !r.hasTicketLifecycle(tr) {
		return task
	}
	if cached, ok := r.ticketCache[tr.TicketID]; ok {
		task.Title = cached.Title
		task.Description = cached.Description
		task.RepoURL = cached.RepoURL
		task.Labels = slices.Clone(cached.Labels)
		task.TicketURL = cached.ExternalURL
	}
	return task
}
