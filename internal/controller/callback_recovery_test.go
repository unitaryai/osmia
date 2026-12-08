package controller

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/internal/taskrun"
)

func TestShadowSuppressesRunCallbacks(t *testing.T) {
	for _, shadowController := range []bool{false, true} {
		name := "shadow runs on a live controller"
		if shadowController {
			name = "live runs on a shadow controller"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			rcv := newCallbackReceiver(t, http.StatusNoContent)
			store := taskrun.NewMemoryStore()
			stored := endedCallbackRun("tr-stored", rcv.url(), taskrun.StateSucceeded)
			stored.Shadow = !shadowController
			stored.Callback = &taskrun.CallbackDelivery{Status: "succeeded", Outcome: taskrun.CallbackPending}
			require.NoError(t, store.Save(ctx, stored))
			tracked := endedCallbackRun("tr-tracked", rcv.url(), taskrun.StateFailed)
			tracked.Shadow = !shadowController
			cfg := testConfig()
			cfg.Shadow = shadowController
			r := NewReconciler(cfg, testLogger(),
				WithTaskRunStore(store),
				WithCallbackHandler(testCallbackHandler(callbackSecret)))
			r.taskRuns[tracked.IdempotencyKey] = tracked

			r.callbacksResumed = r.resumeRunCallbacks(ctx)
			r.runCallbacks(ctx)
			r.waitForCallbacks()

			assert.Empty(t, rcv.received())
			assert.Nil(t, tracked.Callback)
		})
	}
}

// TestReplacedRunStillCallsBack checks that an ended run whose callback has
// not been claimed yet still calls back when a new run for the same ticket
// replaces it in the tracked runs before the next pass.
func TestReplacedRunStillCallsBack(t *testing.T) {
	rcv := newCallbackReceiver(t, http.StatusNoContent)
	old := endedCallbackRun("tr-old", rcv.url(), taskrun.StateSucceeded)
	r := NewReconciler(testConfig(), testLogger(),
		WithCallbackHandler(testCallbackHandler(callbackSecret)))
	r.mu.Lock()
	r.trackRun(old.IdempotencyKey, old)
	replacement := taskrun.New("tr-new", old.IdempotencyKey, old.TicketID, "claude-code")
	r.trackRun(old.IdempotencyKey, replacement)
	r.mu.Unlock()

	r.dispatchRunCallbacks(context.Background())
	r.waitForCallbacks()
	r.dispatchRunCallbacks(context.Background())
	r.waitForCallbacks()

	assert.Equal(t, "tr-old", rcv.onlyCallback().payload.TaskRunID)
	assert.Equal(t, taskrun.CallbackDelivered, old.Callback.Outcome)
	assert.Same(t, replacement, r.taskRuns[old.IdempotencyKey])
	assert.Empty(t, r.endedRuns)
}

// flakyListStore is a task run store whose List fails until it is told to
// recover.
type flakyListStore struct {
	*taskrun.MemoryStore
	failing atomic.Bool
}

func (s *flakyListStore) List(ctx context.Context) ([]*taskrun.TaskRun, error) {
	if s.failing.Load() {
		return nil, errors.New("store unavailable")
	}
	return s.MemoryStore.List(ctx)
}

// TestResumeRetriedAfterStoreFailure checks that when the stored callbacks
// cannot be read at startup they are resumed on a later pass, and that the
// retry never sends again a callback this process has already sent.
func TestResumeRetriedAfterStoreFailure(t *testing.T) {
	rcv := newCallbackReceiver(t, http.StatusNoContent)
	ctx := context.Background()
	store := &flakyListStore{MemoryStore: taskrun.NewMemoryStore()}
	store.failing.Store(true)
	stored := endedCallbackRun("tr-stored", rcv.url(), taskrun.StateSucceeded)
	stored.Callback = &taskrun.CallbackDelivery{Status: "succeeded", Outcome: taskrun.CallbackPending}
	require.NoError(t, store.Save(ctx, stored))
	tracked := endedCallbackRun("tr-tracked", rcv.url(), taskrun.StateFailed)
	r := NewReconciler(testConfig(), testLogger(),
		WithTaskRunStore(store),
		WithCallbackHandler(testCallbackHandler(callbackSecret)))
	r.taskRuns[tracked.IdempotencyKey] = tracked
	require.NoError(t, r.saveFailedRun(ctx, tracked))

	r.callbacksResumed = r.resumeRunCallbacks(ctx)
	require.False(t, r.callbacksResumed)
	r.runCallbacks(ctx)
	r.waitForCallbacks()
	store.failing.Store(false)
	r.runCallbacks(ctx)
	r.waitForCallbacks()
	r.runCallbacks(ctx)
	r.waitForCallbacks()

	sent := map[string]int{}
	for _, req := range rcv.received() {
		sent[req.payload.TaskRunID]++
	}
	assert.Equal(t, map[string]int{"tr-stored": 1, "tr-tracked": 1}, sent)
	assert.True(t, r.callbacksResumed)
	assert.Empty(t, r.callbacksActive)
}

// TestResumeSkipsCallbacksOwnedHere checks that resuming from the store
// leaves alone a pending callback this process is already delivering, and a
// run it tracks, whose stored copy can be stale.
func TestResumeSkipsCallbacksOwnedHere(t *testing.T) {
	rcv := newCallbackReceiver(t, http.StatusNoContent)
	ctx := context.Background()
	store := taskrun.NewMemoryStore()
	inFlight := endedCallbackRun("tr-in-flight", rcv.url(), taskrun.StateSucceeded)
	inFlight.Callback = &taskrun.CallbackDelivery{Status: "succeeded", Outcome: taskrun.CallbackPending}
	tracked := endedCallbackRun("tr-tracked", rcv.url(), taskrun.StateSucceeded)
	for _, tr := range []*taskrun.TaskRun{inFlight, tracked} {
		require.NoError(t, store.Save(ctx, tr))
	}
	r := NewReconciler(testConfig(), testLogger(),
		WithTaskRunStore(store),
		WithCallbackHandler(testCallbackHandler(callbackSecret)))
	r.callbacksActive[inFlight.ID] = struct{}{}
	r.taskRuns[tracked.IdempotencyKey] = tracked

	require.True(t, r.resumeRunCallbacks(ctx))
	r.waitForCallbacks()

	assert.Empty(t, rcv.received())
	assert.Nil(t, tracked.Callback)
}
