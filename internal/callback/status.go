package callback

import "github.com/unitaryai/osmia/internal/taskrun"

// Status is the final state of a run as a callback reports it.
type Status string

const (
	// StatusSucceeded reports a run that completed successfully.
	StatusSucceeded Status = "succeeded"
	// StatusFailed reports a run that failed: the agent said it could not
	// do the task, its Job failed, the watchdog stopped it, or it was
	// rejected at an approval gate.
	StatusFailed Status = "failed"
	// StatusTimedOut reports a run whose last attempt was stopped at its
	// Job's active deadline.
	StatusTimedOut Status = "timed_out"
	// StatusCancelled reports a run its submitter cancelled. No callback is
	// sent for a cancelled run; the status names it should one ever be
	// reported, so the receiver can recognise and ignore it.
	StatusCancelled Status = "cancelled"
)

// EndedStatus returns the status a callback reports for tr, and false while
// tr has not ended. Every Failed run counts as ended: the controller only
// passes through Failed on the way to a retry while holding its lock, so a
// caller that reads tr under that lock never sees such a run as Failed.
func EndedStatus(tr *taskrun.TaskRun) (Status, bool) {
	switch tr.State {
	case taskrun.StateSucceeded:
		return StatusSucceeded, true
	case taskrun.StateTimedOut:
		return StatusTimedOut, true
	case taskrun.StateFailed:
		if tr.Cancelled {
			return StatusCancelled, true
		}
		if tr.DeadlineExceeded {
			return StatusTimedOut, true
		}
		return StatusFailed, true
	default:
		return "", false
	}
}
