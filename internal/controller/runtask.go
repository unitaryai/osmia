package controller

import (
	"slices"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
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
	if !tr.Shadow {
		tr.CallbackURL = task.CallbackURL
	}
}

// taskForRun rebuilds the task with its stored execution settings and the
// latest cached ticket, falling back to the persisted ticket after a restart.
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
		Shadow:        tr.Shadow,
	}
	if !task.Shadow {
		task.CallbackURL = tr.CallbackURL
	}
	if cached, ok := r.ticketCache[ticketCacheKey(tr)]; ok {
		task.Title = cached.Title
		task.Description = cached.Description
		task.RepoURL = cached.RepoURL
		task.Labels = slices.Clone(cached.Labels)
		task.TicketURL = cached.ExternalURL
	}
	return task
}
