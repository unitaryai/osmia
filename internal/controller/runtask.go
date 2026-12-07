package controller

import (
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
	tr.ExecutionMode = task.ExecutionMode
	tr.CheckoutRef = task.CheckoutRef
	tr.CallbackURL = task.CallbackURL
}

// taskForRun starts the engine.Task for another attempt of an existing run:
// a retry, an engine fallback, a continuation, or the launch of a run held at
// pre-start approval. It sets the run's identity and the execution mode,
// checkout ref and callback URL recorded on the run, so a read_only run stays
// read_only on every attempt and still calls back. Callers add the ticket
// fields and per-attempt context.
func (r *Reconciler) taskForRun(tr *taskrun.TaskRun) engine.Task {
	return engine.Task{
		ID:            tr.TicketID,
		TicketID:      tr.TicketID,
		TaskRunID:     tr.ID,
		BranchPrefix:  r.branchPrefix(),
		ExecutionMode: tr.ExecutionMode,
		CheckoutRef:   tr.CheckoutRef,
		CallbackURL:   tr.CallbackURL,
	}
}
