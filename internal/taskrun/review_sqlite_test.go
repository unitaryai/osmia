package taskrun

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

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
			_, err := store.ClaimReview(ctx, run, 1, 5)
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
	require.NoError(t, first.DeliverReviewNotice(ctx, "mr", "merge_request", post("merge_request", nil)))
	lost := errors.New("notice response lost")
	require.ErrorIs(t, first.DeliverReviewNotice(ctx, "mr", "ticket", post("ticket", lost)), lost)
	require.NoError(t, first.Close())

	require.NoError(t, second.DeliverReviewNotice(ctx, "mr", "merge_request", post("merge_request", nil)))
	require.NoError(t, second.DeliverReviewNotice(ctx, "mr", "ticket", post("ticket", nil)))
	assert.Equal(t, map[string]int{"merge_request": 1, "ticket": 2}, posts)
}

func TestSQLiteReviewNoticeLeavesStoreAvailableDuringPost(t *testing.T) {
	path := filepath.Join(t.TempDir(), "review.db")
	store, err := NewSQLiteStore(t.Context(), path, testLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	competing, err := NewSQLiteStore(t.Context(), path, testLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = competing.Close() })

	err = store.DeliverReviewNotice(t.Context(), "mr", "ticket", func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := store.Save(ctx, New("run", "key", "T-1", "codex")); err != nil {
			return err
		}
		err := competing.DeliverReviewNotice(ctx, "mr", "ticket", func(context.Context) error {
			t.Error("the competing store posted a duplicate notice")
			return nil
		})
		require.Error(t, err)
		return nil
	})
	require.NoError(t, err)
}

func TestReviewAndReleaseShareLiveAdmission(t *testing.T) {
	for _, name := range []string{"memory", "sqlite"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			var store TaskRunStore = NewMemoryStore()
			if name == "sqlite" {
				db, err := NewSQLiteStore(ctx, filepath.Join(t.TempDir(), "runs.db"), testLogger())
				require.NoError(t, err)
				t.Cleanup(func() { assert.NoError(t, db.Close()) })
				store = db
			}

			shadow := New("shadow", "shadow", "story", "codex")
			shadow.Shadow, shadow.State, shadow.ConcurrencyKey = true, StateRunning, "shared"
			require.NoError(t, store.Save(ctx, shadow))

			followUp := New("review", "review", "revision", "codex")
			followUp.ParentTicketID, followUp.ConcurrencyKey = "story", "shared"
			followUp.ReviewPRURL, followUp.JobName = "mr", "review-job"
			_, err := store.ClaimReview(ctx, followUp, 3, 1)
			require.NoError(t, err)

			release := New("release", "release", "release-story", "command")
			release.State, release.ConcurrencyKey = StateLaunching, "shared"
			claimRelease := func(limit int) error {
				return store.UpdateMergeReleaseTrain(ctx, MergeReleaseDestination{}, limit,
					func([]*TaskRun) ([]*TaskRun, *TaskRun, error) { return nil, release, nil })
			}
			require.ErrorIs(t, claimRelease(1), ErrAdmissionBlocked)
			require.ErrorIs(t, claimRelease(2), ErrAdmissionBlocked)

			_, err = store.ResolveReviewClaim(ctx, followUp.ID, StateQueued, StateFailed, true)
			require.NoError(t, err)
			require.NoError(t, claimRelease(1))

			story := New("story", "story", "new-story", "codex")
			story.ConcurrencyKey = "shared"
			claimed, err := store.Claim(ctx, story, 2)
			require.NoError(t, err)
			assert.False(t, claimed)
			story.ConcurrencyKey = "other"
			claimed, err = store.Claim(ctx, story, 1)
			require.NoError(t, err)
			assert.False(t, claimed)
		})
	}
}
