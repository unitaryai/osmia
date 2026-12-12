// Package taskrun provides the TaskRunStore interface and in-memory
// implementation for persisting TaskRun records.
package taskrun

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// ErrAdmissionBlocked means another run holds the story, use case or capacity.
var ErrAdmissionBlocked = errors.New("task run admission blocked")

// TaskRunStore is the interface for persisting and querying TaskRun records.
// The default implementation is MemoryStore; future backends (SQLite,
// Postgres) can implement this interface for durable storage.
type TaskRunStore interface {
	// Claim admits a new run or an existing approval if its story and key are free.
	Claim(ctx context.Context, tr *TaskRun, maxActive int) (bool, error)

	// Save persists a TaskRun, creating or updating it by ID.
	Save(ctx context.Context, tr *TaskRun) error

	// SaveIfState writes a run only if its persisted state matches expected.
	// An empty expected state inserts a run whose ID does not yet exist.
	SaveIfState(ctx context.Context, tr *TaskRun, expected State) (bool, error)

	// UpdateIfState loads and updates an existing run under a write lock.
	// The callback returns true to persist its changes and must not call the store.
	UpdateIfState(ctx context.Context, id string, expected State, update func(*TaskRun) (bool, error)) (*TaskRun, error)

	// ClaimReview atomically checks the MR's active run and budget and saves the claim.
	ClaimReview(ctx context.Context, run *TaskRun, limit, maxActive int) (ReviewClaim, error)

	// BeginReviewSubmission records that an unresolved claim may reach Kubernetes.
	BeginReviewSubmission(ctx context.Context, id string) (bool, error)

	// ResolveReviewClaim changes the state of a review claim if it still matches from.
	ResolveReviewClaim(ctx context.Context, id string, from, state State, released bool) (*TaskRun, error)

	// DeliverReviewNotice posts to a destination unless delivery has already succeeded.
	DeliverReviewNotice(ctx context.Context, prURL, destination string, post func(context.Context) error) error

	// RecordDeclinedReviewComments remembers the IDs of permanently declined comments.
	RecordDeclinedReviewComments(ctx context.Context, prURL string, ids []string) error

	// DeclinedReviewComments returns the permanently declined comment IDs for a PR.
	DeclinedReviewComments(ctx context.Context, prURL string) ([]string, error)

	// Get retrieves a TaskRun by its unique ID. Returns an error if the
	// TaskRun does not exist.
	Get(ctx context.Context, id string) (*TaskRun, error)

	// List returns all stored TaskRuns.
	List(ctx context.Context) ([]*TaskRun, error)

	// ListMergeReleaseWork returns releases and origins requiring another poll.
	ListMergeReleaseWork(ctx context.Context) ([]*TaskRun, error)

	// UpdateMergeReleaseTrain atomically updates runs and inserts one optional claim.
	// The callback must not call the store or perform external I/O.
	UpdateMergeReleaseTrain(ctx context.Context, destination MergeReleaseDestination, maxActive int, update MergeReleaseTrainUpdate) error

	// ListByTicketID returns all TaskRuns associated with the given ticket.
	ListByTicketID(ctx context.Context, ticketID string) ([]*TaskRun, error)
}

// MemoryStore is a thread-safe in-memory implementation of TaskRunStore.
type MemoryStore struct {
	mu       sync.RWMutex
	store    map[string]TaskRun
	noticeMu sync.Mutex
	notices  map[[2]string]bool
	declined map[string]map[string]struct{}
}

// NewMemoryStore creates a new MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		store:    make(map[string]TaskRun),
		notices:  make(map[[2]string]bool),
		declined: make(map[string]map[string]struct{}),
	}
}

// Claim checks active runs and inserts the claim under the same lock.
func (m *MemoryStore) Claim(_ context.Context, tr *TaskRun, maxActive int) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	tr.Claimed = false
	if existing, exists := m.store[tr.ID]; exists && (existing.State != StateNeedsHuman ||
		tr.State != StateNeedsHuman || existing.TicketID != tr.TicketID || existing.IdempotencyKey != tr.IdempotencyKey) {
		return false, nil
	}

	if !m.canClaimLocked(tr, maxActive) {
		return false, nil
	}
	tr.Claimed = true
	m.store[tr.ID] = *tr
	return true, nil
}

func (m *MemoryStore) canClaimLocked(tr *TaskRun, maxActive int) bool {
	latest := make(map[string]TaskRun)
	for _, run := range m.store {
		previous, found := latest[run.IdempotencyKey]
		if !found || run.UpdatedAt.After(previous.UpdatedAt) ||
			(run.UpdatedAt.Equal(previous.UpdatedAt) && run.ID > previous.ID) {
			latest[run.IdempotencyKey] = run
		}
	}
	active := 0
	for _, existing := range m.store {
		// A historical Job can reserve a story against new work without
		// blocking another legacy approval from reclaiming capacity.
		waitingApproval := tr.State == StateNeedsHuman && existing.State == StateNeedsHuman &&
			(existing.ApprovalGateType == "continuation" || existing.ApprovalGateType == "pre_merge") && !existing.Claimed
		if existing.ID == tr.ID || existing.Shadow || existing.IsTerminal() ||
			waitingApproval ||
			(existing.TournamentID == "" && latest[existing.IdempotencyKey].ID != existing.ID) ||
			((existing.State == StateQueued || existing.State == StateNeedsHuman) &&
				!existing.Claimed && (existing.JobName == "" || (existing.State != StateNeedsHuman && existing.ReviewPRURL == ""))) {
			continue
		}
		if sameClaimScope(&existing, tr) ||
			(tr.ConcurrencyKey != "" && existing.ConcurrencyKey == tr.ConcurrencyKey) {
			return false
		}
		active++
	}
	return active < maxActive
}

func sameClaimScope(a, b *TaskRun) bool {
	if a.UseCase == TenantIncidentTriage || a.UseCase == TenantReview ||
		b.UseCase == TenantIncidentTriage || b.UseCase == TenantReview {
		return a.UseCase == b.UseCase && a.IdempotencyKey == b.IdempotencyKey
	}
	return storyID(a) == storyID(b)
}

func storyID(tr *TaskRun) string {
	if tr.ParentTicketID != "" {
		return tr.ParentTicketID
	}
	return tr.TicketID
}

// Save persists a TaskRun by its ID, overwriting any previous record.
func (m *MemoryStore) Save(_ context.Context, tr *TaskRun) error {
	if tr == nil {
		return fmt.Errorf("cannot save nil task run")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.store[tr.ID] = *tr
	return nil
}

// SaveIfState compares and writes the state under the same lock.
func (m *MemoryStore) SaveIfState(_ context.Context, tr *TaskRun, expected State) (bool, error) {
	if tr == nil {
		return false, fmt.Errorf("cannot save nil task run")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current, exists := m.store[tr.ID]
	if (!exists && expected != "") || (exists && (expected == "" || current.State != expected)) {
		return false, nil
	}
	m.store[tr.ID] = *tr
	return true, nil
}

// UpdateIfState applies the update under the store lock.
func (m *MemoryStore) UpdateIfState(_ context.Context, id string, expected State, update func(*TaskRun) (bool, error)) (*TaskRun, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	current, exists := m.store[id]
	if !exists {
		return nil, fmt.Errorf("task run %q not found", id)
	}
	snapshot := current
	if snapshot.State != expected {
		return &snapshot, nil
	}
	changed, err := update(&snapshot)
	if err != nil {
		return nil, err
	}
	if changed {
		saved := snapshot
		m.store[id] = saved
	}
	return &snapshot, nil
}

// Get retrieves a TaskRun by ID. Returns an error if not found.
func (m *MemoryStore) Get(_ context.Context, id string) (*TaskRun, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	tr, ok := m.store[id]
	if !ok {
		return nil, fmt.Errorf("task run %q not found", id)
	}
	return &tr, nil
}

// List returns all stored TaskRuns in no guaranteed order.
func (m *MemoryStore) List(_ context.Context) ([]*TaskRun, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	result := make([]*TaskRun, 0, len(m.store))
	for _, tr := range m.store {
		result = append(result, &tr)
	}
	return result, nil
}

// ListMergeReleaseWork returns releases and origins requiring another poll.
func (m *MemoryStore) ListMergeReleaseWork(_ context.Context) ([]*TaskRun, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []*TaskRun
	for _, tr := range m.store {
		if tr.CommentPending != "" || tr.MergeVerificationURL != "" ||
			(tr.MergeReleaseWatch == MergeReleasePending && tr.ObservedMerge != nil) ||
			(tr.MergeRelease != nil && (tr.State == StateLaunching || tr.State == StateRunning || tr.MergeRelease.JobFinalizerPending)) {
			result = append(result, &tr)
		}
	}
	return result, nil
}

// ListByTicketID returns all TaskRuns with the given ticket ID.
func (m *MemoryStore) ListByTicketID(_ context.Context, ticketID string) ([]*TaskRun, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []*TaskRun
	for _, tr := range m.store {
		if tr.TicketID == ticketID {
			result = append(result, &tr)
		}
	}
	return result, nil
}

// RecordDeclinedReviewComments remembers the IDs of permanently declined comments.
func (m *MemoryStore) RecordDeclinedReviewComments(_ context.Context, prURL string, ids []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.declined[prURL] == nil {
		m.declined[prURL] = make(map[string]struct{})
	}
	for _, id := range ids {
		m.declined[prURL][id] = struct{}{}
	}
	return nil
}

// DeclinedReviewComments returns the permanently declined comment IDs for a PR.
func (m *MemoryStore) DeclinedReviewComments(_ context.Context, prURL string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var ids []string
	for id := range m.declined[prURL] {
		ids = append(ids, id)
	}
	return ids, nil
}
