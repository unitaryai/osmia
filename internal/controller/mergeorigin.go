package controller

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/unitaryai/osmia/internal/metrics"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine/command"
)

var mergeRequestPath = regexp.MustCompile(`^(/(?:[\w.-]+/[\w.-]+/pull|(?:[\w.-]+/)+[\w.-]+/-/merge_requests))/([1-9][0-9]*)/?$`)

func (r *Reconciler) verifyMergeReleaseOrigin(ctx context.Context, tr *taskrun.TaskRun) (*taskrun.VerifiedMergeRequest, error) {
	if !r.config.MergeRelease.Enabled || tr.CurrentEngine != command.Name || tr.MergeRelease != nil {
		return nil, nil
	}
	result := tr.Result
	if result == nil || !result.Success || result.MergeRequestURL == "" {
		return nil, fmt.Errorf("the current attempt returned no successful merge request result")
	}
	if tr.TicketID == "" || result.BranchName != r.branchPrefix()+tr.TicketID {
		return nil, fmt.Errorf("the current attempt did not report the branch for this ticket")
	}
	requestURL, number := parseMergeReleaseURL(result.MergeRequestURL)
	if requestURL == "" {
		return nil, fmt.Errorf("the current attempt returned an invalid merge request url")
	}
	ticketRepo := parseMergeReleaseRepo(tr.RepoURL)
	if !sameMergeReleaseRepo(ticketRepo, repoURLFromPRURL(requestURL)) {
		return nil, fmt.Errorf("the reported request belongs to another repository")
	}
	backend, err := r.scmFor(ticketRepo.String())
	if err != nil {
		return nil, fmt.Errorf("no scm backend could verify the request")
	}
	status, err := backend.GetPullRequestStatus(ctx, requestURL)
	if err != nil || status == nil {
		return nil, fmt.Errorf("the scm request lookup failed")
	}
	if status.State != "open" {
		return nil, fmt.Errorf("scm did not report an open request")
	}
	if status.BranchName != result.BranchName {
		return nil, fmt.Errorf("scm reported a different source branch")
	}
	canonical, canonicalNumber := parseMergeReleaseURL(status.URL)
	if canonical == "" || canonicalNumber != number || status.Number != number ||
		!sameMergeReleaseRepo(ticketRepo, repoURLFromPRURL(canonical)) ||
		status.ProjectID <= 0 || status.SourceProjectID != status.ProjectID ||
		status.BaseBranch == "" || backend.Name() == "" {
		return nil, fmt.Errorf("scm could not confirm the request identity, source repository or target branch")
	}
	return &taskrun.VerifiedMergeRequest{
		URL: canonical, Backend: backend.Name(), ProjectID: status.ProjectID,
		Number: number, TargetBranch: status.BaseBranch,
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
	verified, err := r.verifyMergeReleaseOrigin(ctx, &completed)
	if err != nil {
		r.logger.WarnContext(ctx, "merge release watch rejected", "task_run_id", tr.ID, "reason", err)
	}
	originalState := completed.State
	if err := completed.Transition(taskrun.StateSucceeded); err != nil {
		return false, err
	}
	result := completedResult(&completed)
	completed.Result = &result
	if verified != nil {
		completed.VerifiedMergeRequest = verified
		completed.MergeReleaseWatch = taskrun.MergeReleasePending
	}
	mergeOrigin := r.config.MergeRelease.Enabled && completed.CurrentEngine == command.Name
	if mergeOrigin {
		saved, err := r.taskRunStore.SaveIfState(ctx, &completed, originalState)
		if err != nil {
			return false, fmt.Errorf("persisting verified merge release origin: %w", err)
		}
		if !saved {
			stored, err := r.taskRunStore.Get(ctx, tr.ID)
			if err != nil || stored.State != taskrun.StateSucceeded {
				return false, fmt.Errorf("verified merge release origin changed during completion")
			}
			r.mu.Lock()
			tr.State, tr.UpdatedAt, tr.Result = stored.State, stored.UpdatedAt, stored.Result
			r.mu.Unlock()
			metrics.ActiveJobs.Dec()
			r.registerForMergeRelease(stored)
			return false, nil
		}
	}
	r.mu.Lock()
	tr.State, tr.UpdatedAt, tr.Result = completed.State, completed.UpdatedAt, completed.Result
	tr.VerifiedMergeRequest, tr.MergeReleaseWatch = completed.VerifiedMergeRequest, completed.MergeReleaseWatch
	r.mu.Unlock()
	if !mergeOrigin {
		r.saveTaskRunOrLog(ctx, tr)
	}
	return true, nil
}
