package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/unitaryai/osmia/internal/taskrun"
)

const maxMergeReleaseCommentAttempts = 5

func queueMergeReleaseComment(run *taskrun.TaskRun, key, summary string) {
	run.CommentReleaseKey = key
	run.CommentPending = fmt.Sprintf("Release %s\n\n%s", key, summary)
}

func (r *Reconciler) deliverMergeReleaseComment(ctx context.Context, run *taskrun.TaskRun) {
	if r.ticketing == nil || run.CommentPending == "" {
		return
	}
	now := r.mergeReleaseClock.Now()
	if run.CommentNextAttemptAt != nil && now.Before(*run.CommentNextAttemptAt) {
		return
	}
	var reserved, exhausted bool
	pending, err := r.taskRunStore.UpdateIfState(ctx, run.ID, run.State, func(stored *taskrun.TaskRun) (bool, error) {
		if stored.CommentPending == "" || (stored.CommentNextAttemptAt != nil && now.Before(*stored.CommentNextAttemptAt)) {
			return false, nil
		}
		if stored.CommentAttempts >= maxMergeReleaseCommentAttempts {
			stored.CommentPending = ""
			exhausted = true
			return true, nil
		}
		base := max(time.Duration(r.mergeReleasePollInterval.Load()), mergeReleaseWriteTimeout)
		delay := base << stored.CommentAttempts
		if stored.CommentAttempts+1 == maxMergeReleaseCommentAttempts {
			delay = base
		}
		next := now.Add(delay)
		stored.CommentAttempts++
		stored.CommentNextAttemptAt = &next
		reserved = true
		return true, nil
	})
	if err != nil {
		r.logger.ErrorContext(ctx, "reserving merge release comment attempt", "task_run_id", run.ID, "error", err)
		return
	}
	if exhausted {
		r.logMergeReleaseCommentExhausted(ctx, pending)
	}
	if reserved {
		r.postMergeReleaseComment(ctx, pending)
	}
}

func (r *Reconciler) postMergeReleaseComment(ctx context.Context, pending *taskrun.TaskRun) {
	postCtx, cancel := context.WithTimeout(ctx, mergeReleaseWriteTimeout)
	err := r.ticketing.AddComment(postCtx, pending.TicketID, pending.CommentPending)
	cancel()
	if err != nil && pending.CommentAttempts < maxMergeReleaseCommentAttempts {
		r.logger.WarnContext(ctx, "posting merge release comment failed", "release_key", pending.CommentReleaseKey,
			"attempt", pending.CommentAttempts)
		return
	}

	// The attempt has already been persisted. An ambiguous response or failed
	// acknowledgement can only consume one of the remaining attempts.
	if err != nil {
		r.logMergeReleaseCommentExhausted(ctx, pending)
	}
	_, ackErr := r.taskRunStore.UpdateIfState(ctx, pending.ID, pending.State, func(stored *taskrun.TaskRun) (bool, error) {
		if stored.CommentPending == "" || stored.CommentAttempts != pending.CommentAttempts {
			return false, nil
		}
		stored.CommentPending = ""
		return true, nil
	})
	if ackErr != nil {
		r.logger.ErrorContext(ctx, "recording merge release comment outcome", "release_key", pending.CommentReleaseKey, "error", ackErr)
		if err == nil && pending.CommentAttempts == maxMergeReleaseCommentAttempts {
			r.logMergeReleaseCommentExhausted(ctx, pending)
		}
	}
}

func (r *Reconciler) logMergeReleaseCommentExhausted(ctx context.Context, run *taskrun.TaskRun) {
	key := run.CommentReleaseKey
	if key == "" {
		key = run.IdempotencyKey
	}
	r.logger.ErrorContext(ctx, "merge release comment delivery exhausted", "release_key", key, "attempts", run.CommentAttempts)
}

func (r *Reconciler) pollMergeReleaseWork(ctx context.Context) {
	if r.taskRunStore == nil {
		return
	}
	runs, err := r.taskRunStore.ListMergeReleaseWork(ctx)
	if err != nil {
		if ctx.Err() == nil {
			r.logger.ErrorContext(ctx, "reading pending merge release work", "error", err)
		}
		return
	}
	for _, run := range runs {
		var err error
		switch {
		case run.MergeVerificationURL != "":
			err = r.retryMergeReleaseVerification(ctx, run)
		case run.MergeRelease != nil && (run.State == taskrun.StateQueued || run.State == taskrun.StateLaunching):
			err = r.restoreMergeRelease(ctx, run)
		default:
			r.deliverMergeReleaseComment(ctx, run)
		}
		if err != nil && ctx.Err() == nil {
			r.logger.WarnContext(ctx, "reconciling pending merge release work", "task_run_id", run.ID, "error", err)
		}
	}
}
