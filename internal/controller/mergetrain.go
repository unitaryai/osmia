package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/usecase"
	"github.com/unitaryai/osmia/pkg/plugin/scm"
)

var errReleaseOriginNeedsKey = errors.New("release origin needs a concurrency key")

func (r *Reconciler) reconcileMergeReleaseTrain(ctx context.Context, destination taskrun.MergeReleaseDestination) error {
	var claim *taskrun.TaskRun
	var comments, duplicates []*taskrun.TaskRun
	err := r.updateMergeReleaseTrain(ctx, destination, false, func(_ []*taskrun.TaskRun, train mergeReleaseTrain) ([]*taskrun.TaskRun, *taskrun.TaskRun, error) {
		if len(train.queued) == 0 {
			return nil, nil, nil
		}
		comments, duplicates = train.closeSuperseded()
		origin := train.newest
		if train.inFlight || origin == nil {
			return comments, nil, nil
		}
		var claimErr error
		claim, claimErr = r.newMergeReleaseClaim(origin, observedReleaseKey(origin))
		return comments, claim, claimErr
	})
	if errors.Is(err, taskrun.ErrAdmissionBlocked) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("updating merge release train: %w", err)
	}

	// Only the holder of the current claim may submit its Job.
	var launchErr error
	if claim != nil {
		launchErr = r.launchClaimedMergeRelease(ctx, claim)
	}
	for _, origin := range comments {
		r.deliverMergeReleaseComment(ctx, origin)
	}
	for _, origin := range duplicates {
		launchErr = errors.Join(launchErr, r.closeMergeReleaseWatch(ctx, origin.ID, "", ""))
	}
	return launchErr
}

// updateMergeReleaseTrain resolves the latest candidate's key before it can
// supersede older work. Story lookups run outside the store transaction.
func (r *Reconciler) updateMergeReleaseTrain(ctx context.Context, destination taskrun.MergeReleaseDestination, recoveringClaim bool,
	update func([]*taskrun.TaskRun, mergeReleaseTrain) ([]*taskrun.TaskRun, *taskrun.TaskRun, error),
) error {
	var originWithoutKey string
	for {
		var unkeyed *taskrun.TaskRun
		err := r.taskRunStore.UpdateMergeReleaseTrain(ctx, destination, r.maxConcurrentJobs(), func(runs []*taskrun.TaskRun) ([]*taskrun.TaskRun, *taskrun.TaskRun, error) {
			train := inspectMergeReleaseTrain(runs)
			if origin := train.newest; origin != nil && origin.ConcurrencyKey == "" && r.config.Concurrency.KeyFrom != nil && useCaseFor(origin) == usecase.NameTicketing {
				if origin.ID != originWithoutKey {
					unkeyed = origin
					return nil, nil, errReleaseOriginNeedsKey
				}
				// Recovery can renew the older claim while this origin waits for its key.
				train.newest = nil
			}
			return update(runs, train)
		})
		if !errors.Is(err, errReleaseOriginNeedsKey) {
			return err
		}

		origin, err := r.backfillStoredConcurrencyKey(ctx, unkeyed)
		if isPermanentTicketError(err) {
			r.logger.WarnContext(ctx, "could not resolve concurrency key for merge release", "task_run_id", unkeyed.ID, "error", err)
			_, err := r.taskRunStore.UpdateIfState(ctx, unkeyed.ID, unkeyed.State, func(run *taskrun.TaskRun) (bool, error) {
				if run.ConcurrencyKey != "" || run.MergeReleaseWatch != taskrun.MergeReleasePending {
					return false, nil
				}
				run.MergeReleaseWatch = taskrun.MergeReleaseClosed
				return true, nil
			})
			if err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if origin.ConcurrencyKey == "" {
			if !recoveringClaim {
				return nil
			}
			originWithoutKey = unkeyed.ID
		}
	}
}

type mergeReleaseTrain struct {
	queued   []*taskrun.TaskRun
	launched map[string]bool
	noted    map[string]bool
	newest   *taskrun.TaskRun
	latest   *mergeRevision
	inFlight bool
}

type mergeRevision struct {
	requestURL string
	sha        string
	mergedAt   time.Time
	number     int
}

func originMergeRevision(origin *taskrun.TaskRun) mergeRevision {
	return mergeRevision{origin.VerifiedMergeRequest.URL, origin.ObservedMerge.SHA, origin.ObservedMerge.MergedAt, origin.VerifiedMergeRequest.Number}
}

func releaseMergeRevision(run *taskrun.TaskRun) mergeRevision {
	release := run.MergeRelease
	return mergeRevision{release.Request.URL, release.SHA, release.MergedAt, release.Request.Number}
}

func inspectMergeReleaseTrain(runs []*taskrun.TaskRun) mergeReleaseTrain {
	train := mergeReleaseTrain{launched: make(map[string]bool), noted: make(map[string]bool)}
	for _, run := range runs {
		if !run.Shadow && run.VerifiedMergeRequest != nil {
			if run.CommentOnMergeRequest {
				train.noted[run.CommentReleaseKey] = true
			}
			if run.ObservedMerge != nil && run.MergeReleaseWatch == taskrun.MergeReleasePending {
				train.queued = append(train.queued, run)
			}
		}
	}
	for _, run := range runs {
		if run.MergeRelease == nil {
			continue
		}
		train.launched[run.IdempotencyKey] = true
		train.inFlight = train.inFlight || run.State == taskrun.StateLaunching || run.State == taskrun.StateRunning
		revision := releaseMergeRevision(run)
		if train.latest == nil || compareMergeRevisions(revision, *train.latest) > 0 {
			train.latest = &revision
		}
	}
	for _, origin := range train.queued {
		if train.launched[observedReleaseKey(origin)] || (train.latest != nil && compareMergeRevisions(originMergeRevision(origin), *train.latest) <= 0) {
			continue
		}
		if train.newest == nil || compareMergeRevisions(originMergeRevision(origin), originMergeRevision(train.newest)) > 0 {
			train.newest = origin
		}
	}
	return train
}

func (train mergeReleaseTrain) closeSuperseded() (comments, duplicates []*taskrun.TaskRun) {
	for _, origin := range train.queued {
		key := observedReleaseKey(origin)
		if train.launched[key] {
			duplicates = append(duplicates, origin)
			continue
		}
		var summary string
		switch {
		case train.latest != nil && compareMergeRevisions(originMergeRevision(origin), *train.latest) <= 0:
			summary = fmt.Sprintf("Merge SHA %s for the newer release from %s already contains this change.",
				train.latest.sha, train.latest.requestURL)
		case train.newest != nil && compareMergeRevisions(originMergeRevision(origin), originMergeRevision(train.newest)) < 0:
			summary = fmt.Sprintf("This change ships in the release of merge SHA %s from %s.",
				train.newest.ObservedMerge.SHA, train.newest.VerifiedMergeRequest.URL)
		default:
			continue
		}
		origin.MergeReleaseWatch = taskrun.MergeReleaseClosed
		if !train.noted[key] {
			train.noted[key] = true
			queueMergeReleaseComment(origin, key, summary)
			origin.CommentOnMergeRequest = true
		}
		comments = append(comments, origin)
	}
	return comments, duplicates
}

func observedReleaseKey(origin *taskrun.TaskRun) string {
	return releaseKey(origin.VerifiedMergeRequest, origin.ObservedMerge.SHA)
}

func compareMergeRevisions(a, b mergeRevision) int {
	if order := a.mergedAt.Compare(b.mergedAt); order != 0 {
		return order
	}
	return cmp.Compare(a.number, b.number)
}

func (r *Reconciler) verifiedReleaseBackend(request *taskrun.VerifiedMergeRequest) (scm.Backend, error) {
	backend, err := r.scmFor(repoURLFromPRURL(request.URL))
	if err != nil {
		return nil, err
	}
	if backend.Name() != request.Backend || scm.Instance(backend) != request.Instance {
		return nil, fmt.Errorf("scm backend differs from the verified merge request")
	}
	return backend, nil
}

func (r *Reconciler) retryExpiredReleaseClaim(ctx context.Context, expired *taskrun.TaskRun) error {
	var retry, failed *taskrun.TaskRun
	err := r.updateMergeReleaseTrain(ctx, expired.MergeRelease.Request.Destination(), true, func(runs []*taskrun.TaskRun, train mergeReleaseTrain) ([]*taskrun.TaskRun, *taskrun.TaskRun, error) {
		var current, origin *taskrun.TaskRun
		for _, run := range runs {
			switch run.ID {
			case expired.ID:
				current = run
			case expired.MergeRelease.OriginID:
				origin = run
			}
		}
		if current == nil || current.State != taskrun.StateLaunching || !current.MergeRelease.ClaimedAt.Equal(expired.MergeRelease.ClaimedAt) {
			return nil, nil, nil
		}
		newer := train.latest
		if train.newest != nil {
			queued := originMergeRevision(train.newest)
			newer = &queued
		}
		if newer != nil && compareMergeRevisions(*newer, releaseMergeRevision(current)) > 0 {
			_, err := failMergeReleaseLaunch(current, "Release claim was superseded by a newer merge before its Job was created.")
			failed = current
			updates := []*taskrun.TaskRun{current}
			if origin != nil && !train.noted[current.IdempotencyKey] {
				origin.MergeReleaseWatch = taskrun.MergeReleaseClosed
				queueMergeReleaseComment(origin, current.IdempotencyKey,
					fmt.Sprintf("This change ships in the release of merge SHA %s from %s.", newer.sha, newer.requestURL))
				origin.CommentOnMergeRequest = true
				updates = append(updates, origin)
			}
			return updates, nil, err
		}
		release := *current.MergeRelease
		release.ClaimedAt = r.mergeReleaseClock.Now()
		current.MergeRelease = &release
		retry = current
		return []*taskrun.TaskRun{current}, nil, nil
	})
	if err != nil {
		return err
	}
	if failed != nil {
		r.deliverMergeReleaseComment(ctx, failed)
	}
	if retry != nil {
		return r.launchClaimedMergeRelease(ctx, retry)
	}
	return nil
}
