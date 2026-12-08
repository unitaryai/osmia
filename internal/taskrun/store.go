// Package taskrun provides the TaskRunStore interface and in-memory
// implementation for persisting TaskRun records.
package taskrun

import (
	"context"
	"fmt"
	"sync"
)

// TaskRunStore is the interface for persisting and querying TaskRun records.
// The default implementation is MemoryStore; future backends (SQLite,
// Postgres) can implement this interface for durable storage.
type TaskRunStore interface {
	// Save persists a TaskRun, creating or updating it by ID.
	Save(ctx context.Context, tr *TaskRun) error

	// ClaimReview atomically checks the MR's active run and budget and saves the claim.
	ClaimReview(ctx context.Context, run *TaskRun, limit int) (ReviewClaim, error)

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

	// ListByTicketID returns all TaskRuns associated with the given ticket.
	ListByTicketID(ctx context.Context, ticketID string) ([]*TaskRun, error)
}

// MemoryStore is a thread-safe in-memory implementation of TaskRunStore.
type MemoryStore struct {
	mu       sync.RWMutex
	store    map[string]*TaskRun
	noticeMu sync.Mutex
	notices  map[[2]string]bool
	declined map[string]map[string]struct{}
}

// NewMemoryStore creates a new MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		store:    make(map[string]*TaskRun),
		notices:  make(map[[2]string]bool),
		declined: make(map[string]map[string]struct{}),
	}
}

// Save persists a TaskRun by its ID, overwriting any previous record.
func (m *MemoryStore) Save(_ context.Context, tr *TaskRun) error {
	if tr == nil {
		return fmt.Errorf("cannot save nil task run")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.store[tr.ID] = tr
	return nil
}

// Get retrieves a TaskRun by ID. Returns an error if not found.
func (m *MemoryStore) Get(_ context.Context, id string) (*TaskRun, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	tr, ok := m.store[id]
	if !ok {
		return nil, fmt.Errorf("task run %q not found", id)
	}
	return tr, nil
}

// List returns all stored TaskRuns in no guaranteed order.
func (m *MemoryStore) List(_ context.Context) ([]*TaskRun, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	result := make([]*TaskRun, 0, len(m.store))
	for _, tr := range m.store {
		result = append(result, tr)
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
			result = append(result, tr)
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
