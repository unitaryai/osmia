package taskrun

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// ErrReviewActive indicates that the MR already has a claimed or running revision.
var ErrReviewActive = errors.New("a review follow-up is already active")

// ErrReviewFeedbackHandled indicates that a competing run claimed some of the same feedback.
var ErrReviewFeedbackHandled = errors.New("review feedback was already claimed")

// ReviewClaim returns the exhausted run when the budget prevents a new claim.
type ReviewClaim struct {
	Exhausted *TaskRun
}

func checkReviewClaim(runs []*TaskRun, run *TaskRun, limit int) (ReviewClaim, error) {
	revisions := 0
	var latest *TaskRun
	for _, previous := range runs {
		if previous.ReviewPRURL != run.ReviewPRURL || !previous.CountsAsReviewAttempt() {
			continue
		}
		if !previous.IsTerminal() {
			return ReviewClaim{}, ErrReviewActive
		}
		if previous.PriorBranchName != "" && previous.PriorBranchName != run.PriorBranchName {
			return ReviewClaim{}, fmt.Errorf("merge request source branch differs from its previous follow-up")
		}
		if previous.ReviewBudgetExhausted {
			return ReviewClaim{Exhausted: previous}, nil
		}
		if previous.ReviewPipelineID == "" || len(previous.ReviewFeedbackIDs) > 0 {
			revisions++
			if latest == nil || previous.CreatedAt.After(latest.CreatedAt) {
				latest = previous
			}
		}
	}
	if revisions >= limit {
		return ReviewClaim{Exhausted: latest}, nil
	}
	for _, previous := range runs {
		if previous.ReviewPRURL != run.ReviewPRURL || !previous.CountsAsReviewAttempt() {
			continue
		}
		if run.ReviewPipelineID != "" && previous.ReviewPipelineID == run.ReviewPipelineID {
			return ReviewClaim{}, ErrReviewFeedbackHandled
		}
		for _, id := range run.ReviewFeedbackIDs {
			if slices.Contains(previous.ReviewFeedbackIDs, id) {
				return ReviewClaim{}, ErrReviewFeedbackHandled
			}
		}
	}
	run.ReviewBudgetExhausted = len(run.ReviewFeedbackIDs) > 0 && revisions+1 == limit
	return ReviewClaim{}, nil
}

// CountsAsReviewAttempt includes unconfirmed submissions whose Job may have run.
func (tr *TaskRun) CountsAsReviewAttempt() bool {
	return !tr.ReviewClaimReleased && (tr.State != StateQueued || tr.JobName != "")
}

// ClaimReview checks the budget and active run before recording the claim.
func (m *MemoryStore) ClaimReview(_ context.Context, run *TaskRun, limit int) (ReviewClaim, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	runs := make([]*TaskRun, 0, len(m.store))
	for _, previous := range m.store {
		runs = append(runs, previous)
	}
	claim, err := checkReviewClaim(runs, run, limit)
	if err == nil && claim.Exhausted == nil {
		saved := *run
		m.store[run.ID] = &saved
	}
	return claim, err
}

// BeginReviewSubmission records that a live claim may reach Kubernetes.
func (m *MemoryStore) BeginReviewSubmission(_ context.Context, id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tr := m.store[id]
	if tr == nil || tr.State != StateQueued || tr.ReviewSubmissionStarted {
		return false, nil
	}
	tr.ReviewSubmissionStarted = true
	return true, nil
}

// ResolveReviewClaim changes a queued claim once.
func (m *MemoryStore) ResolveReviewClaim(_ context.Context, id string, from, state State, released bool) (*TaskRun, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tr := m.store[id]
	if tr == nil || tr.State != from {
		return nil, nil
	}
	resolved := *tr
	resolved.resolveReview(state, released)
	m.store[id] = &resolved
	return &resolved, nil
}

func (tr *TaskRun) resolveReview(state State, released bool) {
	tr.State = state
	now := time.Now()
	tr.UpdatedAt = now
	if state == StateRunning {
		tr.ReviewLaunchedAt = &now
	}
	if state == StateFailed {
		tr.RetryCount = tr.MaxRetries
	}
	tr.ReviewClaimReleased = released
}

// DeliverReviewNotice records a destination as pending before calling post and
// marks it delivered only after post succeeds. Delivered destinations are skipped.
func (m *MemoryStore) DeliverReviewNotice(ctx context.Context, prURL, destination string, delivered bool, post func(context.Context) error) error {
	m.noticeMu.Lock()
	defer m.noticeMu.Unlock()
	key := [2]string{prURL, destination}
	if previous, ok := m.notices[key]; ok {
		delivered = previous
	}
	m.notices[key] = delivered
	if delivered {
		return nil
	}
	if err := post(ctx); err != nil {
		return err
	}
	m.notices[key] = true
	return nil
}
