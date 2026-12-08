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
		revisions++
		if latest == nil || previous.CreatedAt.After(latest.CreatedAt) {
			latest = previous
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
	run.ReviewBudgetExhausted = revisions+1 == limit
	return ReviewClaim{}, nil
}

// CountsAsReviewAttempt includes unconfirmed submissions whose Job may have run.
func (tr *TaskRun) CountsAsReviewAttempt() bool {
	return !tr.ReviewClaimReleased && (tr.State != StateQueued || tr.JobName != "")
}

// ClaimReview checks the budget and active run before recording the claim.
func (m *MemoryStore) ClaimReview(_ context.Context, run *TaskRun, limit, maxActive int) (ReviewClaim, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	runs := make([]*TaskRun, 0, len(m.store))
	for _, previous := range m.store {
		runs = append(runs, &previous)
	}
	claim, err := checkReviewClaim(runs, run, limit)
	if err == nil && claim.Exhausted == nil {
		if !m.canClaimLocked(run, maxActive) {
			return ReviewClaim{}, ErrAdmissionBlocked
		}
		run.Claimed = true
		m.store[run.ID] = *run
	}
	return claim, err
}

// BeginReviewSubmission records that a live claim may reach Kubernetes.
func (m *MemoryStore) BeginReviewSubmission(_ context.Context, id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tr, exists := m.store[id]
	if !exists || tr.State != StateQueued || tr.ReviewSubmissionStarted {
		return false, nil
	}
	tr.ReviewSubmissionStarted = true
	m.store[id] = tr
	return true, nil
}

// ResolveReviewClaim changes a queued claim once.
func (m *MemoryStore) ResolveReviewClaim(_ context.Context, id string, from, state State, released bool) (*TaskRun, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tr, exists := m.store[id]
	if !exists || tr.State != from {
		return nil, nil
	}
	resolved := tr
	resolved.resolveReview(state, released)
	m.store[id] = resolved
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

// DeliverReviewNotice serialises posts and remembers successful deliveries.
func (m *MemoryStore) DeliverReviewNotice(ctx context.Context, prURL, destination string, post func(context.Context) error) error {
	m.noticeMu.Lock()
	defer m.noticeMu.Unlock()
	key := [2]string{prURL, destination}
	if m.notices[key] {
		return nil
	}
	if err := post(ctx); err != nil {
		return err
	}
	m.notices[key] = true
	return nil
}
