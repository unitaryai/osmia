package controller

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/plugin/scm"
)

const maxMergeReleaseCommentAttempts = 5

func queueMergeReleaseComment(run *taskrun.TaskRun, key, summary string) {
	run.CommentReleaseKey = key
	heading := "Release " + key
	if run.MergeRelease != nil {
		heading += " " + strings.ToLower(string(run.State))
	}
	run.CommentPending = heading + "\n\n" + summary
}

func (r *Reconciler) deliverMergeReleaseComment(ctx context.Context, run *taskrun.TaskRun) {
	if run.CommentPending == "" || (!run.CommentOnMergeRequest && r.ticketing == nil) {
		return
	}
	if run.CommentOnMergeRequest && run.VerifiedMergeRequest == nil {
		r.logger.WarnContext(ctx, "skipping release comment without verified merge request", "task_run_id", run.ID)
		return
	}
	now := r.mergeReleaseClock.Now()
	if run.CommentNextAttemptAt != nil && now.Before(*run.CommentNextAttemptAt) {
		return
	}
	var reserved, exhausted bool
	// Persist the attempt before posting so a crash or lost acknowledgement cannot bypass the limit.
	pending, err := r.taskRunStore.UpdateIfState(ctx, run.ID, run.State, func(stored *taskrun.TaskRun) (bool, error) {
		if stored.CommentPending == "" || (stored.CommentNextAttemptAt != nil && now.Before(*stored.CommentNextAttemptAt)) {
			return false, nil
		}
		if stored.CommentOnMergeRequest && stored.VerifiedMergeRequest == nil {
			r.logger.WarnContext(ctx, "skipping release comment without verified merge request", "task_run_id", stored.ID)
			return false, nil
		}
		if !stored.CommentOnMergeRequest && stored.CommentAttempts >= maxMergeReleaseCommentAttempts {
			stored.CommentPending = ""
			exhausted = true
			return true, nil
		}
		base := max(time.Duration(r.mergeReleasePollInterval.Load()), mergeReleaseWriteTimeout)
		delay := base << min(stored.CommentAttempts, maxMergeReleaseCommentAttempts)
		if stored.CommentOnMergeRequest {
			base = max(base, 3*mergeReleaseWriteTimeout)
			delay = min(time.Hour, min(time.Hour, base)<<min(stored.CommentAttempts, 10))
		} else if stored.CommentAttempts+1 == maxMergeReleaseCommentAttempts {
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
	err := r.sendMergeReleaseComment(ctx, pending)
	if err != nil && (pending.CommentOnMergeRequest || pending.CommentAttempts < maxMergeReleaseCommentAttempts) {
		r.logger.WarnContext(ctx, "posting merge release comment failed", "release_key", pending.CommentReleaseKey,
			"attempt", pending.CommentAttempts)
		return
	}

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

func (r *Reconciler) sendMergeReleaseComment(ctx context.Context, pending *taskrun.TaskRun) error {
	if !pending.CommentOnMergeRequest {
		postCtx, cancel := context.WithTimeout(ctx, mergeReleaseWriteTimeout)
		defer cancel()
		return r.ticketing.AddComment(postCtx, pending.TicketID, pending.CommentPending)
	}
	request := pending.VerifiedMergeRequest
	backend, err := r.verifiedReleaseBackend(request)
	if err != nil {
		return err
	}
	provider, ok := backend.(scm.IdentityProvider)
	if !ok {
		return fmt.Errorf("scm cannot identify the release comment author")
	}
	identityCtx, cancelIdentity := context.WithTimeout(ctx, mergeReleaseWriteTimeout)
	author, err := provider.AuthenticatedUser(identityCtx)
	cancelIdentity()
	if err != nil {
		return err
	}
	if author == "" {
		return fmt.Errorf("scm returned an empty release comment author")
	}
	marker := fmt.Sprintf("<!-- osmia-release:%x -->", sha256.Sum256([]byte(pending.CommentReleaseKey)))
	listCtx, cancelList := context.WithTimeout(ctx, mergeReleaseWriteTimeout)
	notes, err := backend.ListReviewComments(listCtx, request.URL)
	cancelList()
	if err != nil {
		return err
	}
	for _, note := range notes {
		if note.Author == author && slices.Contains(strings.Split(note.Body, "\n"), marker) {
			return nil
		}
	}
	postCtx, cancelPost := context.WithTimeout(ctx, mergeReleaseWriteTimeout)
	defer cancelPost()
	return backend.ReplyToComment(postCtx, request.URL, "", "", pending.CommentPending+"\n\n"+marker)
}

func (r *Reconciler) logMergeReleaseCommentExhausted(ctx context.Context, run *taskrun.TaskRun) {
	key := run.CommentReleaseKey
	if key == "" {
		key = run.IdempotencyKey
	}
	r.logger.ErrorContext(ctx, "merge release comment delivery exhausted", "release_key", key, "attempts", run.CommentAttempts)
}

func (r *Reconciler) pollMergeReleaseWork(ctx context.Context) {
	if r.config.Shadow || r.taskRunStore == nil {
		return
	}
	runs, err := r.taskRunStore.ListMergeReleaseWork(ctx)
	if err != nil {
		if ctx.Err() == nil {
			r.logger.ErrorContext(ctx, "reading pending merge release work", "error", err)
		}
		return
	}
	trains := make(map[taskrun.MergeReleaseDestination]bool)
	for _, run := range runs {
		if run.Shadow {
			continue
		}
		var err error
		switch {
		case run.MergeVerificationURL != "":
			err = r.retryMergeReleaseVerification(ctx, run)
		case run.MergeRelease != nil:
			err = r.restoreMergeRelease(ctx, run)
		case r.config.MergeRelease.Enabled && run.MergeReleaseWatch == taskrun.MergeReleasePending && run.ObservedMerge != nil && run.VerifiedMergeRequest != nil:
			destination := run.VerifiedMergeRequest.Destination()
			if !trains[destination] {
				trains[destination] = true
				err = r.reconcileMergeReleaseTrain(ctx, destination)
			}
		default:
			r.deliverMergeReleaseComment(ctx, run)
		}
		if err != nil && ctx.Err() == nil {
			r.logger.WarnContext(ctx, "reconciling pending merge release work", "task_run_id", run.ID, "error", err)
		}
	}
}
