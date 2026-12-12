package taskrun

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/pkg/engine"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newTestSQLiteStore(t *testing.T, path string) *SQLiteStore {
	t.Helper()
	store, err := NewSQLiteStore(context.Background(), path, testLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// fullyPopulatedTaskRun returns a TaskRun with every field set to a
// non-zero value, used to verify round-trip fidelity through content_json.
func fullyPopulatedTaskRun() *TaskRun {
	heartbeat := time.Date(2026, 1, 15, 9, 0, 0, 0, time.UTC)
	return &TaskRun{
		ID:             "tr-full",
		IdempotencyKey: "key-full",
		TicketID:       "TICKET-42",
		Engine:         "claude-code",
		CurrentEngine:  "codex",
		EngineAttempts: []string{"claude-code", "codex"},
		State:          StateRunning,
		JobName:        "job-tr-full",
		CreatedAt:      time.Date(2026, 1, 15, 8, 0, 0, 0, time.UTC),
		UpdatedAt:      time.Date(2026, 1, 15, 8, 30, 0, 0, time.UTC),
		Result: &engine.TaskResult{
			Success:         true,
			MergeRequestURL: "https://example.com/mr/1",
			BranchName:      "osmia/tr-full",
			Summary:         "did the thing",
			TokenUsage:      &engine.TokenUsage{InputTokens: 100, OutputTokens: 200},
			CostEstimateUSD: 1.23,
			ExitCode:        0,
		},
		HumanQuestion:             "should I proceed?",
		RetryCount:                2,
		MaxRetries:                3,
		HeartbeatAt:               &heartbeat,
		HeartbeatTTLSeconds:       300,
		TokensConsumed:            5000,
		FilesChanged:              7,
		ToolCallsTotal:            42,
		LastToolName:              "Edit",
		ConsecutiveIdenticalTools: 1,
		CostUSD:                   4.56,
		DiagnosisHistory: []DiagnosisRecord{
			{
				Mode:            "flaky-test",
				Confidence:      0.8,
				Evidence:        []string{"log line 1", "log line 2"},
				Prescription:    "retry",
				SuggestedEngine: "aider",
				DiagnosedAt:     time.Date(2026, 1, 15, 8, 15, 0, 0, time.UTC),
			},
		},
		TournamentID:          "tourn-1",
		CandidateIndex:        2,
		TournamentState:       "active",
		ApprovalGateType:      "pre_merge",
		SessionID:             "session-abc",
		ContinuationCount:     1,
		MaxContinuations:      3,
		ConfiguredMaxTurns:    50,
		NotificationThreadRef: "1700000000.000100",
		ParentTicketID:        "TICKET-1",
		ReviewCommentID:       "comment-1",
		ReviewThreadID:        "thread-1",
		ReviewPRURL:           "https://example.com/pr/1",
		UseCase:               "ticketing",
		TicketTitle:           "Fix the flaky test",
		TicketDescription:     "The integration test fails one run in ten.",
		RepoURL:               "https://github.com/org/repo",
		TicketLabels:          []string{"osmia", "flaky"},
		ExecutionMode:         engine.ModeReadOnly,
		CheckoutRef:           "refs/merge-requests/12/head",
		CallbackURL:           "https://hooks.example.com/results",
		Callback: &CallbackDelivery{
			Status:    "failed",
			Outcome:   CallbackFailed,
			Error:     "attempt 5 of 5: callback receiver answered 503",
			UpdatedAt: time.Date(2026, 1, 15, 8, 45, 0, 0, time.UTC),
		},
		FailureReason:    "Job was active longer than specified deadline",
		DeadlineExceeded: true,
	}
}

func TestNewSQLiteStore_Construction(t *testing.T) {
	tests := []struct {
		name string
		path string
	}{
		{name: "temp file path", path: filepath.Join(t.TempDir(), "taskrun.db")},
		{name: "in-memory database", path: ":memory:"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store, err := NewSQLiteStore(ctx, tt.path, testLogger())
			require.NoError(t, err)
			defer func() { _ = store.Close() }()

			list, err := store.List(ctx)
			require.NoError(t, err)
			assert.Empty(t, list)
		})
	}
}

func TestSQLiteStoreRetainsBusyTimeoutAfterConnectionReplacement(t *testing.T) {
	ctx := t.Context()
	store := newTestSQLiteStore(t, filepath.Join(t.TempDir(), "taskrun.db"))
	conn, err := store.db.Conn(ctx)
	require.NoError(t, err)
	require.ErrorIs(t, conn.Raw(func(any) error { return driver.ErrBadConn }), driver.ErrBadConn)

	var timeout int
	require.NoError(t, store.db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout))
	assert.Equal(t, 5000, timeout)
}

func TestSQLiteStore_RoundTripFidelity(t *testing.T) {
	t.Parallel()

	store := newTestSQLiteStore(t, filepath.Join(t.TempDir(), "taskrun.db"))
	ctx := context.Background()

	want := fullyPopulatedTaskRun()
	require.NoError(t, store.Save(ctx, want))

	got, err := store.Get(ctx, want.ID)
	require.NoError(t, err)

	wantJSON, err := json.Marshal(want)
	require.NoError(t, err)
	gotJSON, err := json.Marshal(got)
	require.NoError(t, err)

	assert.JSONEq(t, string(wantJSON), string(gotJSON))
}

func TestSQLiteStore_SaveNilReturnsError(t *testing.T) {
	t.Parallel()

	store := newTestSQLiteStore(t, ":memory:")
	err := store.Save(context.Background(), nil)
	require.Error(t, err)
}

func TestSQLiteStore_UpsertSemantics(t *testing.T) {
	t.Parallel()

	store := newTestSQLiteStore(t, filepath.Join(t.TempDir(), "taskrun.db"))
	ctx := context.Background()

	tr := New("tr-1", "key-1", "TICKET-1", "claude-code")
	require.NoError(t, store.Save(ctx, tr))

	tr.State = StateRunning
	tr.JobName = "job-tr-1"
	tr.TokensConsumed = 1000
	require.NoError(t, store.Save(ctx, tr))

	got, err := store.Get(ctx, "tr-1")
	require.NoError(t, err)
	assert.Equal(t, StateRunning, got.State)
	assert.Equal(t, "job-tr-1", got.JobName)
	assert.Equal(t, 1000, got.TokensConsumed)

	list, err := store.List(ctx)
	require.NoError(t, err)
	assert.Len(t, list, 1, "upsert must not create a duplicate row")
}

func TestSQLiteStore_GetNotFound(t *testing.T) {
	t.Parallel()

	store := newTestSQLiteStore(t, ":memory:")
	ctx := context.Background()

	_, err := store.Get(ctx, "nonexistent")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
	assert.ErrorIs(t, err, sql.ErrNoRows)
}

func TestSQLiteStore_List(t *testing.T) {
	tests := []struct {
		name  string
		setup []*TaskRun
		want  int
	}{
		{
			name:  "empty store returns empty list",
			setup: nil,
			want:  0,
		},
		{
			name: "returns all stored task runs",
			setup: []*TaskRun{
				New("tr-1", "key-1", "TICKET-1", "claude-code"),
				New("tr-2", "key-2", "TICKET-2", "codex"),
				New("tr-3", "key-3", "TICKET-3", "aider"),
			},
			want: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newTestSQLiteStore(t, ":memory:")
			ctx := context.Background()

			for _, tr := range tt.setup {
				require.NoError(t, store.Save(ctx, tr))
			}

			got, err := store.List(ctx)
			require.NoError(t, err)
			assert.Len(t, got, tt.want)
		})
	}
}

func TestSQLiteStore_ListByTicketID(t *testing.T) {
	tests := []struct {
		name     string
		setup    []*TaskRun
		ticketID string
		want     int
	}{
		{
			name: "filters by ticket ID",
			setup: []*TaskRun{
				New("tr-1", "key-1", "TICKET-1", "claude-code"),
				New("tr-2", "key-2", "TICKET-1", "codex"),
				New("tr-3", "key-3", "TICKET-2", "aider"),
			},
			ticketID: "TICKET-1",
			want:     2,
		},
		{
			name: "returns empty for unmatched ticket ID",
			setup: []*TaskRun{
				New("tr-1", "key-1", "TICKET-1", "claude-code"),
			},
			ticketID: "TICKET-999",
			want:     0,
		},
		{
			name:     "empty store returns empty list",
			setup:    nil,
			ticketID: "TICKET-1",
			want:     0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newTestSQLiteStore(t, ":memory:")
			ctx := context.Background()

			for _, tr := range tt.setup {
				require.NoError(t, store.Save(ctx, tr))
			}

			got, err := store.ListByTicketID(ctx, tt.ticketID)
			require.NoError(t, err)
			assert.Len(t, got, tt.want)

			for _, tr := range got {
				assert.Equal(t, tt.ticketID, tr.TicketID)
			}
		})
	}
}

func TestSQLiteStore_ConcurrentSaves(t *testing.T) {
	t.Parallel()

	store := newTestSQLiteStore(t, filepath.Join(t.TempDir(), "taskrun.db"))
	ctx := context.Background()

	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)

	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tr := New(fmt.Sprintf("tr-%d", i), fmt.Sprintf("key-%d", i), "TICKET-1", "claude-code")
			errs <- store.Save(ctx, tr)
		}(i)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		assert.NoError(t, err)
	}

	list, err := store.List(ctx)
	require.NoError(t, err)
	assert.Len(t, list, n)
}

func TestSQLiteStore_Persistence(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "taskrun.db")
	ctx := context.Background()

	store1, err := NewSQLiteStore(ctx, dbPath, testLogger())
	require.NoError(t, err)

	tr := New("tr-persist", "key-persist", "TICKET-1", "claude-code")
	require.NoError(t, store1.Save(ctx, tr))
	require.NoError(t, store1.Close())

	store2 := newTestSQLiteStore(t, dbPath)
	got, err := store2.Get(ctx, "tr-persist")
	require.NoError(t, err)
	assert.Equal(t, "tr-persist", got.ID)
}

// TestSQLiteStore_LoadsRecordWithoutExecutionMode checks that a TaskRun stored
// before ExecutionMode and CheckoutRef existed still loads, with both empty so
// that its mode is inferred from the repository URL as before.
func TestSQLiteStore_LoadsRecordWithoutExecutionMode(t *testing.T) {
	t.Parallel()

	store := newTestSQLiteStore(t, filepath.Join(t.TempDir(), "taskrun.db"))
	ctx := context.Background()
	legacyJSON := `{"id":"tr-legacy","idempotency_key":"key-legacy","ticket_id":"TICKET-1",` +
		`"engine":"claude-code","current_engine":"claude-code","state":"Running",` +
		`"repo_url":"https://github.com/org/repo","retry_count":0,"max_retries":1,` +
		`"heartbeat_ttl_seconds":300,"tokens_consumed":0,"files_changed":0,` +
		`"tool_calls_total":0,"consecutive_identical_tools":0,"cost_usd":0,` +
		`"created_at":"2026-01-15T08:00:00Z","updated_at":"2026-01-15T08:00:00Z"}`
	_, err := store.db.ExecContext(ctx,
		`INSERT INTO task_runs (id, idempotency_key, ticket_id, state, job_name, content_json, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"tr-legacy", "key-legacy", "TICKET-1", string(StateRunning), "", legacyJSON,
		"2026-01-15T08:00:00Z", "2026-01-15T08:00:00Z",
	)
	require.NoError(t, err)

	got, err := store.Get(ctx, "tr-legacy")
	require.NoError(t, err)

	assert.Empty(t, got.ExecutionMode)
	assert.Empty(t, got.CheckoutRef)
	assert.Equal(t, "https://github.com/org/repo", got.RepoURL)
}

// TestSQLiteStore_LoadsRecordWithoutCallback checks that a TaskRun stored
// before the callback fields existed still loads, with no callback URL, so
// that it never sends one, and no callback record.
func TestSQLiteStore_LoadsRecordWithoutCallback(t *testing.T) {
	t.Parallel()

	store := newTestSQLiteStore(t, filepath.Join(t.TempDir(), "taskrun.db"))
	ctx := context.Background()
	legacyJSON := `{"id":"tr-legacy","idempotency_key":"key-legacy","ticket_id":"TICKET-1",` +
		`"engine":"claude-code","current_engine":"claude-code","state":"Failed",` +
		`"execution_mode":"read_only","checkout_ref":"main","retry_count":1,"max_retries":1,` +
		`"heartbeat_ttl_seconds":300,"tokens_consumed":0,"files_changed":0,` +
		`"tool_calls_total":0,"consecutive_identical_tools":0,"cost_usd":0,` +
		`"created_at":"2026-01-15T08:00:00Z","updated_at":"2026-01-15T08:00:00Z"}`
	_, err := store.db.ExecContext(ctx,
		`INSERT INTO task_runs (id, idempotency_key, ticket_id, state, job_name, content_json, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"tr-legacy", "key-legacy", "TICKET-1", string(StateFailed), "", legacyJSON,
		"2026-01-15T08:00:00Z", "2026-01-15T08:00:00Z",
	)
	require.NoError(t, err)

	got, err := store.Get(ctx, "tr-legacy")
	require.NoError(t, err)

	assert.Empty(t, got.CallbackURL)
	assert.Nil(t, got.Callback)
	assert.Empty(t, got.FailureReason)
	assert.False(t, got.DeadlineExceeded)
	assert.Equal(t, engine.ModeReadOnly, got.ExecutionMode)
}

// TestSQLiteStore_LoadsRecordWithoutTicketLabels checks that a TaskRun stored
// before TicketLabels existed still loads, with no labels and the rest of
// its ticket intact.
func TestSQLiteStore_LoadsRecordWithoutTicketLabels(t *testing.T) {
	t.Parallel()

	store := newTestSQLiteStore(t, filepath.Join(t.TempDir(), "taskrun.db"))
	ctx := context.Background()
	legacyJSON := `{"id":"tr-legacy","idempotency_key":"key-legacy","ticket_id":"TICKET-1",` +
		`"engine":"claude-code","current_engine":"claude-code","state":"Running",` +
		`"ticket_title":"Fix the flaky test","ticket_description":"It fails one run in ten.",` +
		`"repo_url":"https://github.com/org/repo","execution_mode":"read_only",` +
		`"retry_count":0,"max_retries":1,` +
		`"heartbeat_ttl_seconds":300,"tokens_consumed":0,"files_changed":0,` +
		`"tool_calls_total":0,"consecutive_identical_tools":0,"cost_usd":0,` +
		`"created_at":"2026-01-15T08:00:00Z","updated_at":"2026-01-15T08:00:00Z"}`
	_, err := store.db.ExecContext(ctx,
		`INSERT INTO task_runs (id, idempotency_key, ticket_id, state, job_name, content_json, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"tr-legacy", "key-legacy", "TICKET-1", string(StateRunning), "", legacyJSON,
		"2026-01-15T08:00:00Z", "2026-01-15T08:00:00Z",
	)
	require.NoError(t, err)

	got, err := store.Get(ctx, "tr-legacy")
	require.NoError(t, err)

	assert.Empty(t, got.TicketLabels)
	assert.Equal(t, "Fix the flaky test", got.TicketTitle)
	assert.Equal(t, "It fails one run in ten.", got.TicketDescription)
	assert.Equal(t, "https://github.com/org/repo", got.RepoURL)
	assert.Equal(t, engine.ModeReadOnly, got.ExecutionMode)
}

func TestClaimKeepsLegacyRunActiveDuringContinuationApproval(t *testing.T) {
	stores := map[string]func(*testing.T) TaskRunStore{
		"memory": func(*testing.T) TaskRunStore { return NewMemoryStore() },
		"sqlite": func(t *testing.T) TaskRunStore { return newTestSQLiteStore(t, ":memory:") },
	}
	for name, open := range stores {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			store := open(t)
			held := New("held", "held", "42", "claude-code")
			held.State, held.ApprovalGateType = StateNeedsHuman, "continuation"
			held.JobName, held.ConcurrencyKey = "earlier-job", "shared"
			require.NoError(t, store.Save(ctx, held))

			waiting := New("waiting", "waiting", "43", "claude-code")
			waiting.ConcurrencyKey = "shared"
			claimed, err := store.Claim(ctx, waiting, 2)
			require.NoError(t, err)
			assert.False(t, claimed, "continuation approval must keep the recovered key reserved")
		})
	}
}

func TestClaimRecoversLegacyPreMergeApprovalsOneAtATime(t *testing.T) {
	stores := map[string]func(*testing.T) TaskRunStore{
		"memory": func(*testing.T) TaskRunStore { return NewMemoryStore() },
		"sqlite": func(t *testing.T) TaskRunStore { return newTestSQLiteStore(t, ":memory:") },
	}
	for name, open := range stores {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			store := open(t)
			first := New("first", "first", "42", "claude-code")
			second := New("second", "second", "43", "claude-code")
			for _, run := range []*TaskRun{first, second} {
				run.State, run.ApprovalGateType = StateNeedsHuman, "pre_merge"
				run.JobName, run.ConcurrencyKey = run.ID+"-old-job", "shared"
				require.NoError(t, store.Save(ctx, run))
			}
			newRun := New("new", "new", "44", "claude-code")
			claimed, err := store.Claim(ctx, newRun, 1)
			require.NoError(t, err)
			require.False(t, claimed)

			claimed, err = store.Claim(ctx, first, 1)
			require.NoError(t, err)
			require.True(t, claimed)
			claimed, err = store.Claim(ctx, second, 1)
			require.NoError(t, err)
			require.False(t, claimed)

			require.NoError(t, first.Transition(StateSucceeded))
			require.NoError(t, store.Save(ctx, first))
			claimed, err = store.Claim(ctx, second, 1)
			require.NoError(t, err)
			assert.True(t, claimed)
		})
	}
}

func TestSQLiteClaimIgnoresSupersededRunningRows(t *testing.T) {
	for _, ticketID := range []string{"original-story", "another-story"} {
		t.Run(ticketID, func(t *testing.T) {
			ctx := t.Context()
			store := newTestSQLiteStore(t, ":memory:")
			old := New("z-old", "original-story-1", "original-story", "codex")
			old.State = StateRunning
			old.UpdatedAt = time.Date(2026, 1, 1, 0, 0, 0, 100, time.UTC)
			require.NoError(t, store.Save(ctx, old))

			latest := New("a-latest", old.IdempotencyKey, old.TicketID, "codex")
			latest.State = StateSucceeded
			latest.UpdatedAt = old.UpdatedAt.Add(time.Nanosecond)
			require.NoError(t, store.Save(ctx, latest))

			next := New("next", ticketID+"-1", ticketID, "codex")
			limit := 1
			if ticketID == old.TicketID {
				limit = 2
			}
			claimed, err := store.Claim(ctx, next, limit)
			require.NoError(t, err)
			assert.True(t, claimed)
		})
	}
}
