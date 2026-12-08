package controller

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/usecase"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

// repoURLPattern matches GitHub and GitLab repository URLs in free text.
// It captures URLs like https://github.com/org/repo or
// https://gitlab.com/group/subgroup/project — stopping at whitespace,
// quotes, angle brackets, or closing parentheses.
var repoURLPattern = regexp.MustCompile(
	`https?://(?:github\.com|gitlab\.com)/[^\s)"'<>]+`,
)

// RepoURLPoller asks a human for a repository URL and polls for the
// answer. Implementations may use Slack, Teams, or any other channel.
type RepoURLPoller interface {
	// AskForRepoURL posts a question and blocks until the human replies
	// with a URL or the timeout expires. threadTS, when non-empty, causes
	// the question to be posted as a threaded reply.
	AskForRepoURL(ctx context.Context, ticketID, ticketTitle, threadTS string) (string, error)
}

// extractRepoURL scans text for a GitHub or GitLab repository URL and
// returns the first match. Returns empty string if none found.
func extractRepoURL(text string) string {
	match := repoURLPattern.FindString(text)
	if match == "" {
		return ""
	}
	// Strip common trailing punctuation that may have been captured
	// from markdown or prose (e.g. trailing period, comma, colon).
	match = strings.TrimRight(match, ".,;:!?")
	return match
}

// resolveRepoURL attempts to fill in a missing RepoURL on the ticket
// by extracting it from the description. This only handles the
// synchronous extraction step — Slack polling is handled asynchronously
// by startRepoURLPoll.
func (r *Reconciler) resolveRepoURL(ctx context.Context, ticket *ticketing.Ticket) bool {
	if url := extractRepoURL(ticket.Description); url != "" {
		r.logger.InfoContext(ctx, "extracted repo URL from ticket description",
			"ticket_id", ticket.ID,
			"repo_url", url,
		)
		ticket.RepoURL = url
		return true
	}
	return false
}

// startRepoURLPoll creates a TaskRun in NeedsHuman state and starts a
// background goroutine that polls the configured RepoURLPoller. When a
// URL is received the ticket cache is updated and processing resumes via
// resumeAfterRepoURL. This method returns immediately so ProcessTicket
// does not block the reconcile loop.
func (r *Reconciler) startRepoURLPoll(ctx context.Context, ticket ticketing.Ticket, idempotencyKey string, engineChain []string) error {
	engineName := engineChain[0]
	tr := taskrun.New(
		fmt.Sprintf("tr-%s-%d", ticket.ID, time.Now().UnixMilli()),
		idempotencyKey,
		ticket.ID,
		engineName,
	)
	tr.CurrentEngine = engineName
	tr.EngineAttempts = []string{engineName}
	tagTaskRun(tr, usecase.NameTicketing)

	if err := tr.Transition(taskrun.StateNeedsHuman); err != nil {
		return fmt.Errorf("transitioning to NeedsHuman: %w", err)
	}
	tr.HumanQuestion = "provide repository URL"
	tr.ApprovalGateType = "missing_repo_url"

	r.mu.Lock()
	r.trackRun(idempotencyKey, tr)
	r.engineChains[idempotencyKey] = engineChain
	tr.EngineChain = engineChain
	r.mu.Unlock()

	if err := r.taskRunStore.Save(ctx, tr); err != nil {
		r.logger.ErrorContext(ctx, "failed to save task run after repo URL gate",
			"task_run_id", tr.ID,
			"error", err,
		)
	}

	// Post a notification to get a thread reference, then start polling
	// in that thread so the question lands in the right place.
	threadRef := r.runNotifyStart(ctx, ticket)
	// tr is already published, so other goroutines may read it.
	r.mu.Lock()
	tr.NotificationThreadRef = threadRef
	r.mu.Unlock()

	r.logger.InfoContext(ctx, "waiting for repo URL via Slack",
		"ticket_id", ticket.ID,
		"task_run_id", tr.ID,
	)

	go r.pollRepoURL(context.Background(), tr.ID, ticket, threadRef)
	return nil
}

// pollRepoURL runs in a background goroutine, polling the RepoURLPoller
// for a human-provided repository URL. On success it records the URL and
// resumes processing; on failure it marks the ticket as failed.
func (r *Reconciler) pollRepoURL(ctx context.Context, taskRunID string, ticket ticketing.Ticket, threadRef string) {
	url, err := r.repoURLPoller.AskForRepoURL(ctx, ticket.ID, ticket.Title, threadRef)
	if err != nil || url == "" {
		reason := "no repo URL provided via Slack"
		if err != nil {
			reason = fmt.Sprintf("slack repo URL request failed: %v", err)
		}
		r.logger.WarnContext(ctx, reason, "ticket_id", ticket.ID)
		r.failRepoURLTaskRun(ctx, taskRunID, reason)
		return
	}

	if err := validateRepositoryURLForStorage(url); err != nil {
		r.failRepoURLTaskRun(ctx, taskRunID, err.Error())
		return
	}

	r.logger.InfoContext(ctx, "received repo URL from Slack",
		"ticket_id", ticket.ID,
		"repo_url", url,
	)

	// ProcessTicket validates guard rails only after a URL is known, so a
	// ticket that arrived without one reaches here unchecked. Without this
	// a URL typed into Slack would bypass allowed_repos entirely.
	ticket.RepoURL = url
	if err := r.validateGuardRails(ticket); err != nil {
		r.logger.WarnContext(ctx, "ticket rejected by guard rails",
			"ticket_id", ticket.ID,
			"reason", err,
		)
		r.failRepoURLTaskRun(ctx, taskRunID, fmt.Sprintf("guard rail violation: %v", err))
		return
	}

	r.mu.Lock()
	// Update the ticket cache with the resolved URL.
	r.ticketCache[ticket.ID] = ticket
	// Record the resolved URL on the run before releasing the approval gate.
	for _, tr := range r.taskRuns {
		if tr.ID == taskRunID {
			tr.RepoURL = url
			break
		}
	}
	r.mu.Unlock()

	// Resume processing by resolving the approval gate.
	if err := r.ResolveApproval(ctx, taskRunID, true, "slack-repo-url-poller"); err != nil {
		r.logger.ErrorContext(ctx, "failed to resume after repo URL resolution",
			"task_run_id", taskRunID,
			"error", err,
		)
	}
}

// validateRepositoryURLForStorage refuses URLs whose userinfo would be a
// credential; SSH and SCP-style addresses keep their user name.
func validateRepositoryURLForStorage(raw string) error {
	scheme, _, _ := strings.Cut(strings.TrimSpace(raw), ":")
	isHTTP := strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https")
	parsed, err := url.Parse(raw)
	if err != nil && !isHTTP {
		return nil
	}
	if err != nil || (parsed.User != nil && !strings.EqualFold(parsed.Scheme, "ssh")) ||
		(isHTTP && parsed.Host == "" && strings.Contains(raw, "@")) {
		return fmt.Errorf("repository URL is malformed or contains userinfo")
	}
	return nil
}

// failRepoURLTaskRun marks the ticket and the TaskRun held at the
// missing_repo_url gate as failed, and persists the TaskRun so the failure
// survives a restart.
//
// The failure is final: no job ran, and retrying cannot produce a repository
// URL or make a rejected one allowed. Exhausting the retry budget makes the
// TaskRun terminal. Otherwise IsTerminal reports it as retryable, so
// activeJobCount counts it against MaxConcurrentJobs although no job exists,
// and enough of them stop the controller polling for new tickets.
func (r *Reconciler) failRepoURLTaskRun(ctx context.Context, taskRunID, reason string) {
	r.mu.Lock()
	var target *taskrun.TaskRun
	for _, tr := range r.taskRuns {
		if tr.ID == taskRunID {
			target = tr
			break
		}
	}
	if target == nil || !r.failWaitingTaskRunLocked(ctx, target) {
		r.mu.Unlock()
		return
	}
	key := target.IdempotencyKey
	if r.repoURLHandbacks == nil {
		r.repoURLHandbacks = make(map[string]struct{})
	}
	r.repoURLHandbacks[key] = struct{}{}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.repoURLHandbacks, key)
		r.mu.Unlock()
	}()

	if r.taskRunStore != nil {
		if err := r.saveFailedRun(ctx, target); err != nil {
			r.logger.ErrorContext(ctx, "failed to save task run after repository URL failure", "task_run_id", target.ID, "error", err)
		}
	}
	_ = r.markTicketFailed(ctx, target.TicketID, target.NotificationThreadRef, failureReason{summary: reason})
}
