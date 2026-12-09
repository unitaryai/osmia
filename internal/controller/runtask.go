package controller

import (
	"slices"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

// recordTaskOnRun saves task details for recovery, with callback URLs reserved
// for live runs. Callers hold r.mu where tr is shared.
func recordTaskOnRun(tr *taskrun.TaskRun, task engine.Task) {
	tr.TicketTitle = task.Title
	tr.TicketURL = task.TicketURL
	tr.TicketDescription = task.Description
	tr.RepoURL = task.RepoURL
	tr.TicketLabels = slices.Clone(task.Labels)
	tr.ExecutionMode = task.ExecutionMode
	tr.CheckoutRef = task.CheckoutRef
	tr.BaseRef = task.BaseRef
	tr.ContextRepos = slices.Clone(task.ContextRepos)
	if !tr.Shadow {
		tr.CallbackURL = task.CallbackURL
	}
}

// taskForRun rebuilds a task using stored execution settings and current ticket
// details. The stored repository pins command credentials across attempts, and
// the stored context repositories keep every attempt reading the same ones.
// Callers must not hold r.mu.
func (r *Reconciler) taskForRun(tr *taskrun.TaskRun) engine.Task {
	r.mu.RLock()
	defer r.mu.RUnlock()

	task := engine.Task{
		ID:            tr.TicketID,
		TicketID:      tr.TicketID,
		TaskRunID:     tr.ID,
		Title:         tr.TicketTitle,
		TicketURL:     tr.TicketURL,
		Description:   tr.TicketDescription,
		RepoURL:       tr.RepoURL,
		Labels:        slices.Clone(tr.TicketLabels),
		BranchPrefix:  r.branchPrefix(),
		ExecutionMode: tr.ExecutionMode,
		CheckoutRef:   tr.CheckoutRef,
		BaseRef:       tr.BaseRef,
		ContextRepos:  slices.Clone(tr.ContextRepos),
		Shadow:        tr.Shadow,
	}
	if !task.Shadow {
		task.CallbackURL = tr.CallbackURL
	}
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
	ticket, ok := r.ticketCache[ticketCacheKey(tr)]
	return ticket, ok
}
