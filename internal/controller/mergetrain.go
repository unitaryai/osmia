package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/plugin/scm"
)

func (r *Reconciler) reconcileMergeReleaseTrain(ctx context.Context, destination taskrun.MergeReleaseDestination) error {
	for {
		var claim, historicalRelease *taskrun.TaskRun
		var historicalRequest *taskrun.VerifiedMergeRequest
		var comments, duplicates []*taskrun.TaskRun
		err := r.taskRunStore.UpdateMergeReleaseTrain(ctx, destination, func(runs []*taskrun.TaskRun) ([]*taskrun.TaskRun, *taskrun.TaskRun, error) {
			train := inspectMergeReleaseTrain(runs)
			if len(train.queued) == 0 {
				return nil, nil, nil
			}
			historicalRequest, historicalRelease = train.historicalRequest, train.historicalRelease
			if historicalRequest != nil {
				return nil, nil, nil
			}
			comments, duplicates = train.closeSuperseded()
			if !train.inFlight && train.newest != nil {
				var claimErr error
				claim, claimErr = r.newMergeReleaseClaim(train.newest, observedReleaseKey(train.newest))
				return comments, claim, claimErr
			}
			return comments, nil, nil
		})
		if err != nil {
			return fmt.Errorf("updating merge release train: %w", err)
		}
		if historicalRequest != nil {
			if err := r.recordHistoricalMerge(ctx, historicalRequest, historicalRelease); err != nil {
				return err
			}
			continue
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
}

type mergeReleaseTrain struct {
	queued            []*taskrun.TaskRun
	launched          map[string]bool
	noted             map[string]bool
	newest            *taskrun.TaskRun
	latest            *mergeRevision
	historicalRequest *taskrun.VerifiedMergeRequest
	historicalRelease *taskrun.TaskRun
	inFlight          bool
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

func releaseMergeRevision(run, origin *taskrun.TaskRun) mergeRevision {
	release := run.MergeRelease
	_, number := parseMergeReleaseURL(release.RequestURL)
	if release.Request != nil {
		number = release.Request.Number
	}
	if release.MergedAt != nil {
		return mergeRevision{release.RequestURL, release.SHA, *release.MergedAt, number}
	}
	if origin != nil && origin.ObservedMerge != nil {
		return originMergeRevision(origin)
	}
	// The old claim time is an upper bound when the merge record is unavailable.
	return mergeRevision{release.RequestURL, release.SHA, releaseClaimTime(run), number}
}

func inspectMergeReleaseTrain(runs []*taskrun.TaskRun) mergeReleaseTrain {
	train := mergeReleaseTrain{launched: make(map[string]bool), noted: make(map[string]bool)}
	origins := make(map[string]*taskrun.TaskRun)
	for _, run := range runs {
		if run.VerifiedMergeRequest != nil {
			origins[run.ID] = run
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
		origin := origins[run.MergeRelease.OriginID]
		if run.MergeRelease.MergedAt == nil && (origin == nil || origin.ObservedMerge == nil) {
			request := run.MergeRelease.Request
			if request == nil && origin != nil {
				request = origin.VerifiedMergeRequest
			}
			if request != nil {
				train.historicalRequest, train.historicalRelease = request, run
				continue
			}
		}
		revision := releaseMergeRevision(run, origin)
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

func (r *Reconciler) recordHistoricalMerge(ctx context.Context, request *taskrun.VerifiedMergeRequest, released *taskrun.TaskRun) error {
	sha := released.MergeRelease.SHA
	backend, err := r.verifiedReleaseBackend(request)
	if err != nil {
		return err
	}
	status, err := backend.GetPullRequestStatus(ctx, request.URL)
	var mergedAt time.Time
	if err != nil {
		var response *scm.HTTPStatusError
		if !errors.Is(err, scm.ErrInvalidPullRequestURL) &&
			(!errors.As(err, &response) || (response.StatusCode != http.StatusNotFound && response.StatusCode != http.StatusGone)) {
			return fmt.Errorf("reading merge time for an existing release: %w", err)
		}
		// A deleted request has no recoverable time and sorts before observed merges.
	} else if status == nil || status.State != "merged" || status.ProjectID != request.ProjectID || status.Number != request.Number ||
		status.BaseBranch != request.TargetBranch || status.MergeSHA != sha || status.MergedAt.IsZero() {
		return fmt.Errorf("scm could not verify merge time for existing release %q", released.ID)
	} else {
		mergedAt = status.MergedAt
	}
	_, err = r.taskRunStore.UpdateIfState(ctx, released.ID, released.State, func(run *taskrun.TaskRun) (bool, error) {
		if run.MergeRelease.MergedAt != nil {
			return false, nil
		}
		release := *run.MergeRelease
		release.Request, release.MergedAt = request, &mergedAt
		run.MergeRelease = &release
		return true, nil
	})
	return err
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
	request := expired.MergeRelease.Request
	if request == nil {
		origin, err := r.taskRunStore.Get(ctx, expired.MergeRelease.OriginID)
		if err != nil {
			return fmt.Errorf("recovering destination for release claim %q: %w", expired.ID, err)
		}
		request = origin.VerifiedMergeRequest
		if request == nil {
			return fmt.Errorf("release claim %q has no verified destination", expired.ID)
		}
	}
	var retry, failed, historicalRelease *taskrun.TaskRun
	var historicalRequest *taskrun.VerifiedMergeRequest
	err := r.taskRunStore.UpdateMergeReleaseTrain(ctx, request.Destination(), func(runs []*taskrun.TaskRun) ([]*taskrun.TaskRun, *taskrun.TaskRun, error) {
		var current, origin *taskrun.TaskRun
		for _, run := range runs {
			switch run.ID {
			case expired.ID:
				current = run
			case expired.MergeRelease.OriginID:
				origin = run
			}
		}
		if current == nil || current.State != taskrun.StateLaunching || !releaseClaimTime(current).Equal(releaseClaimTime(expired)) {
			return nil, nil, nil
		}
		train := inspectMergeReleaseTrain(runs)
		if train.historicalRequest != nil && len(train.queued) != 0 {
			historicalRequest, historicalRelease = train.historicalRequest, train.historicalRelease
			return nil, nil, nil
		}
		newer := train.latest
		if train.newest != nil {
			queued := originMergeRevision(train.newest)
			newer = &queued
		}
		if newer != nil && compareMergeRevisions(*newer, releaseMergeRevision(current, origin)) > 0 {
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
	if historicalRequest != nil {
		return r.recordHistoricalMerge(ctx, historicalRequest, historicalRelease)
	}
	if failed != nil {
		r.deliverMergeReleaseComment(ctx, failed)
	}
	if retry != nil {
		return r.launchClaimedMergeRelease(ctx, retry)
	}
	return nil
}
