// Package reviewpoller monitors pull/merge requests created by Osmia,
// classifies incoming review comments, and emits follow-up task requests
// for actionable feedback.
package reviewpoller

import (
	"time"

	"github.com/unitaryai/osmia/pkg/plugin/scm"
)

// Classification describes how a review comment should be handled.
type Classification int

const (
	// ClassificationIgnore indicates the comment should be ignored
	// (e.g. bot comment, empty body, or posted by Osmia itself).
	ClassificationIgnore Classification = iota
	// ClassificationInformational indicates the comment is informational
	// (e.g. LGTM, compliment) and requires no action.
	ClassificationInformational
	// ClassificationRequiresAction indicates the comment requests a code
	// change or fix and should trigger a follow-up task.
	ClassificationRequiresAction
)

// ClassifiedComment pairs a ReviewComment with its classification result.
type ClassifiedComment struct {
	scm.ReviewComment
	Classification Classification
	Severity       string // "info", "warning", or "error"
	Reason         string
}

// TrackedPR is a pull or merge request that Osmia is monitoring for
// incoming review comments.
type TrackedPR struct {
	mergeOriginID string
	// PRURL is the HTML URL of the pull/merge request.
	PRURL string
	// TicketID is the originating ticket identifier.
	TicketID string
	// OriginalTitle is the ticket title used when the PR was opened.
	OriginalTitle string
	// OriginalDescription is the ticket description used when the PR was opened.
	OriginalDescription string
	// RepoURL is the repository URL for the PR.
	RepoURL string
	// pending holds the request reservation until the reconciler reports its outcome.
	pending bool
	// ProcessedIDs is the set of comment IDs that have already been handled.
	ProcessedIDs map[string]bool
	// RegisteredAt is when this PR was first registered for monitoring.
	RegisteredAt time.Time
	// IgnoreBefore guards against replaying feedback already handled before recovery.
	IgnoreBefore time.Time
	// LastFollowUpAt is when the most recent follow-up was launched.
	// A pipeline that failed before it is not acted on: the
	// follow-up will push a new commit, which runs CI again.
	LastFollowUpAt time.Time
	// HandledPipelineID is the ID of the last failed pipeline that was acted
	// on or deliberately passed over, so each failed run is handled once.
	HandledPipelineID string
}

// MergeObservation is the terminal SCM state of a request watched for release.
type MergeObservation struct {
	OriginID string
	Backend  string
	Instance string
	Request  scm.PullRequest
}

// RestoredPR describes a pull/merge request to resume monitoring after a
// controller restart, reconstructed from persisted TaskRuns rather than from
// a live task completion.
type RestoredPR struct {
	// PRURL is the HTML URL of the pull/merge request.
	PRURL string
	// TicketID is the originating ticket identifier.
	TicketID string
	// OriginalTitle is the ticket title, if it was recorded.
	OriginalTitle string
	// OriginalDescription is the ticket description, if it was recorded.
	OriginalDescription string
	// RepoURL is the repository URL for the PR.
	RepoURL string
	// ProcessedIDs identifies comments already delivered to follow-up jobs.
	ProcessedIDs []string
	// HandledPipelineID is the latest failed pipeline delivered to a job.
	HandledPipelineID string
	// HandledUntil is the comment watermark for the origin and older runs
	// that do not record the exact feedback IDs.
	HandledUntil time.Time
	// LastFollowUpAt is when the most recent follow-up was launched,
	// or zero when there has been none. A failed pipeline from
	// before it is not acted on again.
	LastFollowUpAt time.Time
}

// FollowUpRequest is emitted when an actionable comment, or a failed CI
// pipeline, is found on a tracked PR. The controller drains these and
// submits new K8s Jobs.
type FollowUpRequest struct {
	// EngineName identifies the verified origin engine.
	EngineName string
	// SourceRepoURL is the SCM-reported repository that owns BranchName.
	SourceRepoURL string
	// PRURL is the HTML URL of the pull/merge request.
	PRURL string
	// BranchName is the source branch reported by the SCM backend.
	BranchName string
	// HeadSHA is the source commit verified at dispatch.
	HeadSHA string
	// TicketID is the originating ticket identifier.
	TicketID string
	// OriginalTitle is the ticket title.
	OriginalTitle string
	// OriginalDescription is the original ticket description.
	OriginalDescription string
	// Labels are the verified origin run’s ticket labels used for profile selection.
	Labels []string
	// Comments is the set of actionable comments that triggered this follow-up.
	// Multiple comments from a single poll are batched into one request.
	Comments []ClassifiedComment
	// ReplyToComments enables acknowledgement and completion replies.
	ReplyToComments bool
	// FailedPipeline is the failed CI pipeline that triggered this
	// follow-up, or nil when only review comments did.
	FailedPipeline *scm.Pipeline
}

// CommentIDs returns the IDs of the comments in the batch.
func (r FollowUpRequest) CommentIDs() []string {
	ids := make([]string, 0, len(r.Comments))
	for _, comment := range r.Comments {
		ids = append(ids, comment.ID)
	}
	return ids
}
