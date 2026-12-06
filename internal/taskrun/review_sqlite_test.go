package taskrun

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSQLiteReviewClaimSerialisesCompetingTransactions(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "review.db")
	first, err := NewSQLiteStore(ctx, path, testLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Close() })
	second, err := NewSQLiteStore(ctx, path, testLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = second.Close() })

	start := make(chan struct{})
	outcomes := make(chan error, 2)
	var group sync.WaitGroup
	for i, store := range []*SQLiteStore{first, second} {
		group.Add(1)
		go func() {
			defer group.Done()
			id := []string{"first", "second"}[i]
			run := New(id, id, "T-1", "codex")
			run.ReviewPRURL, run.JobName = "mr", id
			run.ReviewFeedbackIDs = []string{id}
			<-start
			_, err := store.ClaimReview(ctx, run, 1)
			outcomes <- err
		}()
	}
	close(start)
	group.Wait()
	close(outcomes)
	claimed := 0
	for err := range outcomes {
		if err == nil {
			claimed++
		} else {
			require.ErrorIs(t, err, ErrReviewActive)
		}
	}
	assert.Equal(t, 1, claimed)
	runs, err := first.List(ctx)
	require.NoError(t, err)
	require.Len(t, runs, 1)
}

func TestSQLiteReviewNoticeRestartsOnlyUndeliveredDestination(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "review.db")
	first, err := NewSQLiteStore(ctx, path, testLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Close() })
	second, err := NewSQLiteStore(ctx, path, testLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = second.Close() })

	observer, err := NewSQLiteStore(ctx, path, testLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = observer.Close() })
	posts := map[string]int{}
	post := func(destination string, postErr error) func(context.Context) error {
		return func(ctx context.Context) error {
			var delivered bool
			err := observer.db.QueryRowContext(ctx, "SELECT delivered FROM review_budget_notices WHERE pr_url = ? AND destination = ?", "mr", destination).Scan(&delivered)
			require.NoError(t, err, "pending must be committed before posting")
			require.False(t, delivered)
			posts[destination]++
			return postErr
		}
	}
	require.NoError(t, first.DeliverReviewNotice(ctx, "mr", "merge_request", false, post("merge_request", nil)))
	lost := errors.New("notice response lost")
	require.ErrorIs(t, first.DeliverReviewNotice(ctx, "mr", "ticket", false, post("ticket", lost)), lost)
	require.NoError(t, first.Close())

	require.NoError(t, second.DeliverReviewNotice(ctx, "mr", "merge_request", false, post("merge_request", nil)))
	require.NoError(t, second.DeliverReviewNotice(ctx, "mr", "ticket", false, post("ticket", nil)))
	assert.Equal(t, map[string]int{"merge_request": 1, "ticket": 2}, posts)
}
