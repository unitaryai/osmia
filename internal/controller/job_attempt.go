package controller

import "github.com/unitaryai/osmia/internal/taskrun"

// claimJobAttempt serialises completion and watchdog termination for the
// observed attempt. A Job lookup or watchdog verdict can outlive that attempt.
func (r *Reconciler) claimJobAttempt(tr *taskrun.TaskRun, jobName string, state taskrun.State) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if tr.JobName != jobName || tr.State != state {
		return false
	}
	if _, claimed := r.claimedAttempts[tr.ID]; claimed {
		return false
	}
	if r.claimedAttempts == nil {
		r.claimedAttempts = make(map[string]struct{})
	}
	r.claimedAttempts[tr.ID] = struct{}{}
	return true
}

func (r *Reconciler) releaseJobAttempt(taskRunID string) {
	r.mu.Lock()
	delete(r.claimedAttempts, taskRunID)
	r.mu.Unlock()
}
