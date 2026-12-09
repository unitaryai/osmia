package controller

import (
	"context"
	"fmt"

	"github.com/unitaryai/osmia/internal/taskrun"
)

func (r *Reconciler) saveTerminalRun(ctx context.Context, tr *taskrun.TaskRun) error {
	r.terminalMu.Lock()
	defer r.terminalMu.Unlock()
	return r.saveTerminalRunLocked(ctx, tr)
}

func (r *Reconciler) saveTerminalRunLocked(ctx context.Context, tr *taskrun.TaskRun) error {
	err := r.taskRunStore.Save(ctx, tr)
	if err != nil {
		if r.terminalSaves == nil {
			r.terminalSaves = make(map[string]taskrun.TaskRun)
		}
		r.terminalSaves[tr.ID] = *tr
		r.logger.ErrorContext(ctx, "will retry saving terminal task run", "task_run_id", tr.ID, "error", err)
	} else {
		delete(r.terminalSaves, tr.ID)
	}
	return err
}

func (r *Reconciler) retryTerminalSaves(ctx context.Context) error {
	r.terminalMu.Lock()
	defer r.terminalMu.Unlock()

	var retryErr error
	for id, tr := range r.terminalSaves {
		if err := r.taskRunStore.Save(ctx, &tr); err != nil {
			retryErr = fmt.Errorf("saving terminal task run %q: %w", id, err)
			continue
		}
		delete(r.terminalSaves, id)
		if tr.PendingMissingJobReport {
			r.recoverClaims.Store(true)
		} else if tr.State == taskrun.StateFailed {
			r.queueFailedCallback(&tr)
		}
	}
	return retryErr
}
