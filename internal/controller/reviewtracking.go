package controller

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
)

// reviewRestoreWindow bounds how far back restoreReviewTracking looks for
// PRs/MRs to resume watching. A PR opened longer ago than this and still open
// is almost certainly abandoned; without a bound every restart would re-add
// every open PR Osmia has ever opened, each costing a status request on every
// poll. Merged and closed PRs drop out on their first poll regardless.
const reviewRestoreWindow = 30 * 24 * time.Hour

// registerForReview starts review monitoring for the PR/MR a task opened.
//
// The ticket's title, description and repository are taken from the ticket
// cache when present and from the TaskRun otherwise. Before the TaskRun
// carried them, registration was skipped entirely on a cache miss, which is
// exactly what a controller restart during a running job produces: that job's
// PR was then never watched.
func (r *Reconciler) registerForReview(tr *taskrun.TaskRun, prURL string) {
	if r.config.Shadow || tr.Shadow || r.reviewPoller == nil || prURL == "" || !r.hasTicketLifecycle(tr) {
		return
	}
	if r.config.ReviewResponse.Enabled {
		r.registerReviewComments(tr, prURL)
	}
}

func (r *Reconciler) registerReviewComments(tr *taskrun.TaskRun, prURL string) {
	title, description, repoURL := tr.TicketTitle, tr.TicketDescription, tr.RepoURL

	cached, ok := r.cachedTicketForRun(tr)
	if ok {
		title, description, repoURL = cached.Title, cached.Description, cached.RepoURL
	}
	if repoURL == "" {
		repoURL = repoURLFromPRURL(prURL)
	}

	r.reviewPoller.Register(prURL, tr.TicketID, title, description, repoURL)
}

// restoreReviewTracking resumes review monitoring after a restart.
//
// The review poller keeps its list of watched PRs in memory, so before this
// any restart, including the autoscaler moving the controller to another
// node, silently stopped Osmia following up on every PR it had opened. The
// TaskRun store does persist which PR each task opened, so the list is
// rebuilt from it. With the in-memory store this finds nothing, which is
// correct: there is nothing to restore from.
func (r *Reconciler) restoreReviewTracking(ctx context.Context) bool {
	if r.config.Shadow || r.reviewPoller == nil || r.taskRunStore == nil {
		return true
	}

	runs, err := r.taskRunStore.List(ctx)
	if err != nil {
		r.reviewRestorePending = true
		r.logger.WarnContext(ctx, "could not restore review monitoring; will retry",
			"error", err,
		)
		return false
	}

	restoredAll := true
	if r.config.ReviewResponse.Enabled {
		for _, tr := range runs {
			if !tr.Shadow && tr.State != taskrun.StateQueued {
				r.queueReviewBudgetNotice(tr)
			}
		}

		// Only a run with a ticket lifecycle is watched for review comments. A
		// review task's run reports whatever its agent writes, which may name
		// a PR, and following that PR up would act on the request ID as if it
		// were a ticket.
		watched := make([]*taskrun.TaskRun, 0, len(runs))
		for _, tr := range runs {
			if r.hasTicketLifecycle(tr) {
				watched = append(watched, tr)
			}
		}
		restored, pending := reviewTrackingFromTaskRuns(watched, time.Now(), r.reviewRestorePRs)
		r.reviewRestorePRs = pending
		for _, pr := range restored {
			ids, err := r.taskRunStore.DeclinedReviewComments(ctx, pr.PRURL)
			if err != nil {
				r.logger.WarnContext(ctx, "could not restore declined review comments", "pr_url", pr.PRURL, "error", err)
				restoredAll = false
				pending[pr.PRURL] = struct{}{}
				continue
			}
			pr.ProcessedIDs = append(pr.ProcessedIDs, ids...)
			r.reviewPoller.Restore(pr)
		}
		r.logger.InfoContext(ctx, "restored review monitoring from persisted task runs", "prs", len(restored))
	}

	if r.config.MergeRelease.Enabled {
		for _, tr := range runs {
			r.registerForMergeRelease(tr)
		}
	}
	r.reviewRestorePending = !restoredAll || len(r.reviewRestorePRs) != 0
	return !r.reviewRestorePending
}

func (r *Reconciler) registerForMergeRelease(tr *taskrun.TaskRun) {
	if r.config.Shadow || tr.Shadow || r.reviewPoller == nil || !r.config.MergeRelease.Enabled || tr.MergeReleaseWatch != taskrun.MergeReleasePending ||
		tr.State != taskrun.StateSucceeded || tr.VerifiedMergeRequest == nil || tr.VerifiedMergeRequest.Instance == "" || tr.ObservedMerge != nil {
		return
	}
	if tr.AttemptFinishedAt == nil || tr.AttemptFinishedAt.IsZero() {
		r.logger.Warn("merge release watch has no agent termination time", "task_run_id", tr.ID)
		return
	}
	prURL := tr.VerifiedMergeRequest.URL
	r.reviewPoller.WatchMerge(prURL, tr.ID, repoURLFromPRURL(prURL))
}

// reviewTrackingFromTaskRuns works out which PRs to resume watching from the
// persisted TaskRuns, and how much of each PR's history was already handled.
//
// A watermark prevents replay when an attempt lacks exact feedback IDs.
func reviewTrackingFromTaskRuns(runs []*taskrun.TaskRun, now time.Time, only map[string]struct{}) ([]reviewpoller.RestoredPR, map[string]struct{}) {
	origins := make(map[string]*taskrun.TaskRun)
	legacyWatermarks := make(map[string]time.Time)
	lastFollowUp := make(map[string]*taskrun.TaskRun)
	processed := make(map[string][]string)
	pending := make(map[string]struct{})

	for _, tr := range runs {
		if tr.Shadow {
			continue
		}
		if tr.ReviewPRURL != "" {
			prURL := tr.ReviewPRURL
			if _, selected := only[prURL]; only != nil && !selected {
				continue
			}
			if tr.State == taskrun.StateQueued {
				if tr.PendingJobName != "" || tr.JobName != "" {
					pending[prURL] = struct{}{}
				}
				continue
			}
			if tr.ReviewClaimReleased || tr.JobName == "" {
				continue
			}
			processed[prURL] = append(processed[prURL], tr.ReviewFeedbackIDs...)
			if last := lastFollowUp[prURL]; last == nil || tr.CreatedAt.After(last.CreatedAt) {
				lastFollowUp[prURL] = tr
			}
			if len(tr.ReviewFeedbackIDs) == 0 && tr.ReviewPipelineID == "" && tr.CreatedAt.After(legacyWatermarks[prURL]) {
				legacyWatermarks[prURL] = tr.CreatedAt
			}
			continue
		}
		if tr.State != taskrun.StateSucceeded || tr.Result == nil || tr.Result.MergeRequestURL == "" ||
			tr.MergeRelease != nil || tr.MergeReleaseWatch == taskrun.MergeReleaseClosed {
			continue
		}
		if now.Sub(tr.UpdatedAt) > reviewRestoreWindow {
			continue
		}
		prURL := tr.Result.MergeRequestURL
		if _, selected := only[prURL]; only != nil && !selected {
			continue
		}
		// A ticket retried to success can report the same PR more than once;
		// keep the most recent run, whose metadata is freshest.
		if existing, ok := origins[prURL]; !ok || tr.UpdatedAt.After(existing.UpdatedAt) {
			origins[prURL] = tr
		}
	}

	restored := make([]reviewpoller.RestoredPR, 0, len(origins))
	for prURL, tr := range origins {
		// Defer watching this PR until its pending Job is confirmed or abandoned.
		if _, waiting := pending[prURL]; waiting {
			continue
		}
		handledUntil := tr.UpdatedAt
		if last := legacyWatermarks[prURL]; last.After(handledUntil) {
			handledUntil = last
		}
		repoURL := tr.RepoURL
		if repoURL == "" {
			repoURL = repoURLFromPRURL(prURL)
		}
		pr := reviewpoller.RestoredPR{
			PRURL:               prURL,
			TicketID:            tr.TicketID,
			OriginalTitle:       tr.TicketTitle,
			OriginalDescription: tr.TicketDescription,
			RepoURL:             repoURL,
			ProcessedIDs:        processed[prURL],
			HandledUntil:        handledUntil,
		}
		if last := lastFollowUp[prURL]; last != nil {
			pr.LastFollowUpAt = last.CreatedAt
			if last.ReviewLaunchedAt != nil {
				pr.LastFollowUpAt = *last.ReviewLaunchedAt
			}
			pr.HandledPipelineID = last.ReviewPipelineID
		}
		restored = append(restored, pr)
	}
	return restored, pending
}

// repoURLFromPRURL derives a repository URL from a GitLab merge request or
// GitHub pull request URL, for TaskRuns recorded before the repository was
// persisted. It returns the input unchanged if it matches neither shape,
// which still routes to the right SCM backend since routing is by host.
func repoURLFromPRURL(prURL string) string {
	u, err := url.Parse(prURL)
	if err != nil {
		return prURL
	}
	path := u.Path
	switch {
	case strings.Contains(path, "/-/merge_requests/"):
		path = path[:strings.LastIndex(path, "/-/merge_requests/")]
	case strings.Contains(path, "/pull/"):
		path = path[:strings.LastIndex(path, "/pull/")]
	default:
		return prURL
	}
	u.Path = path
	u.RawQuery, u.Fragment = "", ""
	return u.String()
}
