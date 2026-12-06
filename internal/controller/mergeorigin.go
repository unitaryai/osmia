package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/unitaryai/osmia/internal/metrics"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine/command"
	"github.com/unitaryai/osmia/pkg/plugin/scm"
)

var mergeRequestPath = regexp.MustCompile(`^(/(?:[\w.-]+/[\w.-]+/pull|(?:[\w.-]+/)+[\w.-]+/-/merge_requests))/([1-9][0-9]*)/?$`)

type mergeReleaseCandidate struct {
	requestURL string
	number     int
	repo       *url.URL
}

func (r *Reconciler) mergeReleaseCandidate(tr *taskrun.TaskRun) (mergeReleaseCandidate, error) {
	result := tr.Result
	if result == nil || !result.Success || result.MergeRequestURL == "" {
		return mergeReleaseCandidate{}, fmt.Errorf("the current attempt returned no successful merge request result")
	}
	if tr.TicketID == "" || result.BranchName != r.branchPrefix()+tr.TicketID {
		return mergeReleaseCandidate{}, fmt.Errorf("the current attempt did not report the branch for this ticket")
	}
	if tr.AttemptStartedAt == nil || tr.AttemptStartedAt.IsZero() {
		return mergeReleaseCandidate{}, fmt.Errorf("the current attempt has no verified start time")
	}
	requestURL, number := parseMergeReleaseURL(result.MergeRequestURL)
	if requestURL == "" {
		return mergeReleaseCandidate{}, fmt.Errorf("the current attempt returned an invalid merge request url")
	}
	ticketRepo := parseMergeReleaseRepo(tr.RepoURL)
	if !sameMergeReleaseRepo(ticketRepo, repoURLFromPRURL(requestURL)) {
		return mergeReleaseCandidate{}, fmt.Errorf("the reported request belongs to another repository")
	}
	return mergeReleaseCandidate{requestURL: requestURL, number: number, repo: ticketRepo}, nil
}

var errMergeVerificationPending = errors.New("merge release verification pending")

func (r *Reconciler) verifyMergeReleaseOrigin(ctx context.Context, tr *taskrun.TaskRun, candidate mergeReleaseCandidate) (*taskrun.VerifiedMergeRequest, error) {
	backend, err := r.scmFor(candidate.repo.String())
	if err != nil {
		return nil, fmt.Errorf("%w: no scm backend available", errMergeVerificationPending)
	}
	instance := scm.Instance(backend)
	if instance == "" {
		return nil, fmt.Errorf("the scm backend has no verified instance url")
	}
	status, err := backend.GetPullRequestStatus(ctx, candidate.requestURL)
	if err != nil {
		if errors.Is(err, scm.ErrInvalidPullRequestURL) {
			return nil, fmt.Errorf("the request URL does not match the configured scm backend")
		}
		var response *scm.HTTPStatusError
		if errors.As(err, &response) {
			code := response.StatusCode
			if code >= 400 && code < 500 && code != http.StatusRequestTimeout &&
				code != http.StatusTooManyRequests && code != http.StatusForbidden {
				return nil, fmt.Errorf("the scm request lookup was rejected with http %d", code)
			}
			return nil, fmt.Errorf("%w: the scm request lookup returned http %d", errMergeVerificationPending, code)
		}
		return nil, fmt.Errorf("%w: the scm request lookup failed", errMergeVerificationPending)
	}
	if status == nil {
		return nil, fmt.Errorf("%w: the scm request lookup returned no status", errMergeVerificationPending)
	}
	if status.State != "open" {
		return nil, fmt.Errorf("scm did not report an open request")
	}
	if status.BranchName != tr.Result.BranchName {
		return nil, fmt.Errorf("scm reported a different source branch")
	}
	if !slices.Contains(r.config.MergeRelease.AllowedAuthors, status.Author) {
		return nil, fmt.Errorf("the scm request author is not allowed")
	}
	if status.CreatedAt.IsZero() || status.CreatedAt.Before(*tr.AttemptStartedAt) {
		return nil, fmt.Errorf("the scm request was not created during this attempt")
	}
	if status.BaseBranch != r.config.MergeRelease.TargetBranch {
		return nil, fmt.Errorf("the scm request targets a different branch")
	}
	canonical, canonicalNumber := parseMergeReleaseURL(status.URL)
	if canonical == "" || canonicalNumber != candidate.number || status.Number != candidate.number ||
		!sameMergeReleaseRepo(candidate.repo, repoURLFromPRURL(canonical)) ||
		status.ProjectID <= 0 || status.SourceProjectID != status.ProjectID || backend.Name() == "" {
		return nil, fmt.Errorf("scm could not confirm the request identity or source repository")
	}
	return &taskrun.VerifiedMergeRequest{
		URL: canonical, Backend: backend.Name(), Instance: instance, ProjectID: status.ProjectID,
		Number: status.Number, TargetBranch: status.BaseBranch,
	}, nil
}

func parseMergeReleaseURL(rawURL string) (string, int) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil {
		return "", 0
	}
	parts := mergeRequestPath.FindStringSubmatch(u.Path)
	if parts == nil {
		return "", 0
	}
	number, err := strconv.Atoi(parts[2])
	if err != nil {
		return "", 0
	}
	u.Host = strings.ToLower(u.Host)
	u.Path = parts[1] + "/" + parts[2]
	u.RawPath, u.RawQuery, u.Fragment, u.ForceQuery = "", "", "", false
	return u.String(), number
}

func parseMergeReleaseRepo(rawURL string) *url.URL {
	if strings.HasPrefix(rawURL, "git@") {
		host, path, ok := strings.Cut(rawURL, ":")
		if !ok {
			return nil
		}
		rawURL = "ssh://" + host + "/" + path
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" || u.Path == "" ||
		(u.Scheme != "https" && u.Scheme != "http" && u.Scheme != "ssh") {
		return nil
	}
	return u
}

func sameMergeReleaseRepo(ticket *url.URL, requestRepo string) bool {
	repo := parseMergeReleaseRepo(requestRepo)
	if ticket == nil || repo == nil || !strings.EqualFold(ticket.Hostname(), repo.Hostname()) {
		return false
	}
	if ticket.Scheme != "ssh" && mergeRepoPort(ticket) != mergeRepoPort(repo) {
		return false
	}
	ticketPath := strings.TrimSuffix(strings.TrimSuffix(ticket.Path, "/"), ".git")
	return strings.EqualFold(ticketPath, strings.TrimSuffix(repo.Path, "/"))
}

func mergeRepoPort(u *url.URL) string {
	port := u.Port()
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		return ""
	}
	return port
}

func (r *Reconciler) persistSuccessfulTask(ctx context.Context, tr *taskrun.TaskRun) (bool, error) {
	r.mu.RLock()
	completed := *tr
	r.mu.RUnlock()

	mergeOrigin := r.config.MergeRelease.Enabled && completed.CurrentEngine == command.Name && completed.MergeRelease == nil
	if mergeOrigin {
		candidate, err := r.mergeReleaseCandidate(&completed)
		if err == nil {
			if completed.MergeVerificationURL == "" {
				completed.MergeVerificationURL = candidate.requestURL
				saved, saveErr := r.taskRunStore.SaveIfState(ctx, &completed, completed.State)
				if saveErr != nil {
					return false, fmt.Errorf("persisting pending merge release verification: %w", saveErr)
				}
				if !saved {
					return false, r.adoptSuccessfulOrigin(ctx, tr)
				}
				r.mu.Lock()
				tr.MergeVerificationURL = candidate.requestURL
				r.mu.Unlock()
			}
			completed.VerifiedMergeRequest, err = r.verifyMergeReleaseOrigin(ctx, &completed, candidate)
		}
		if errors.Is(err, errMergeVerificationPending) {
			return false, err
		}
		if err != nil {
			r.logger.WarnContext(ctx, "merge release watch rejected", "task_run_id", tr.ID, "reason", err)
		}
		if completed.VerifiedMergeRequest != nil {
			completed.MergeReleaseWatch = taskrun.MergeReleasePending
		}
	}

	originalState := completed.State
	if err := completed.Transition(taskrun.StateSucceeded); err != nil {
		return false, err
	}
	result := completedResult(&completed)
	completed.Result = &result
	completed.MergeVerificationURL = ""
	if mergeOrigin {
		saved, err := r.taskRunStore.SaveIfState(ctx, &completed, originalState)
		if err != nil {
			return false, fmt.Errorf("persisting verified merge release origin: %w", err)
		}
		if !saved {
			return false, r.adoptSuccessfulOrigin(ctx, tr)
		}
	}
	r.mu.Lock()
	tr.State, tr.UpdatedAt, tr.Result = completed.State, completed.UpdatedAt, completed.Result
	tr.VerifiedMergeRequest, tr.MergeReleaseWatch = completed.VerifiedMergeRequest, completed.MergeReleaseWatch
	tr.MergeVerificationURL = ""
	r.mu.Unlock()
	if !mergeOrigin {
		r.saveTaskRunOrLog(ctx, tr)
	}
	return true, nil
}

func (r *Reconciler) adoptSuccessfulOrigin(ctx context.Context, tr *taskrun.TaskRun) error {
	stored, err := r.taskRunStore.Get(ctx, tr.ID)
	if err != nil {
		return err
	}
	if stored.State != taskrun.StateSucceeded {
		return fmt.Errorf("merge release origin changed during completion")
	}
	r.mu.Lock()
	wasActive := tr.State != taskrun.StateSucceeded
	tr.State, tr.UpdatedAt, tr.Result = stored.State, stored.UpdatedAt, stored.Result
	tr.MergeVerificationURL = ""
	r.mu.Unlock()
	if wasActive {
		metrics.ActiveJobs.Dec()
	}
	r.registerForMergeRelease(stored)
	return nil
}

func (r *Reconciler) retryMergeReleaseVerification(ctx context.Context, run *taskrun.TaskRun) error {
	if !r.config.MergeRelease.Enabled {
		return nil
	}
	r.adoptTaskRun(run)
	r.mu.RLock()
	tr := r.taskRuns[run.IdempotencyKey]
	current := *tr
	r.mu.RUnlock()
	if current.ID != run.ID || current.State != run.State ||
		!r.claimJobAttempt(tr, current.JobName, current.State) {
		return nil
	}
	defer r.releaseJobAttempt(tr.ID)
	if current.MergeVerificationURL == "" {
		r.mu.Lock()
		tr.MergeVerificationURL, tr.AttemptStartedAt, tr.Result = run.MergeVerificationURL, run.AttemptStartedAt, run.Result
		r.mu.Unlock()
	}
	if current.State == taskrun.StateNeedsHuman {
		return r.resolvePreMergeApproval(ctx, tr)
	}
	return r.completeSuccessfulJob(ctx, tr)
}
