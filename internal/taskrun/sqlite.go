package taskrun

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"time"

	_ "modernc.org/sqlite" // Pure Go SQLite driver.

	"github.com/unitaryai/osmia/pkg/engine"
)

const createTaskRunsTable = `CREATE TABLE IF NOT EXISTS task_runs (
	id TEXT PRIMARY KEY,
	idempotency_key TEXT NOT NULL,
	ticket_id TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL,
	job_name TEXT NOT NULL DEFAULT '',
	content_json TEXT NOT NULL,
	created_at DATETIME NOT NULL,
	updated_at DATETIME NOT NULL
)`

const createTaskRunsIdempotencyIdx = `CREATE INDEX IF NOT EXISTS idx_task_runs_idempotency_key ON task_runs(idempotency_key)`

const createTaskRunsTicketIdx = `CREATE INDEX IF NOT EXISTS idx_task_runs_ticket_id ON task_runs(ticket_id)`

const createTaskRunsStateIdx = `CREATE INDEX IF NOT EXISTS idx_task_runs_state ON task_runs(state)`

const mergeReleaseWork = `json_extract(content_json, '$.comment_pending') <> ''
	OR json_extract(content_json, '$.merge_verification_url') <> ''
	OR (state = 'Launching' AND json_extract(content_json, '$.merge_release') IS NOT NULL)`

const createTaskRunsMergeReleaseWorkIdx = `CREATE INDEX IF NOT EXISTS idx_task_runs_merge_release_work ON task_runs(id) WHERE ` + mergeReleaseWork

const recoveringMergeRelease = `(state = 'Running' AND json_extract(content_json, '$.merge_release') IS NOT NULL)
	OR json_extract(content_json, '$.merge_release.job_finalizer_pending') = 1`

const createTaskRunsRecoveringMergeReleaseIdx = `CREATE INDEX IF NOT EXISTS idx_task_runs_recovering_merge_release ON task_runs(id) WHERE ` + recoveringMergeRelease

const queuedMergeRelease = `json_extract(content_json, '$.merge_release_watch') = 'pending'
	AND json_extract(content_json, '$.observed_merge') IS NOT NULL`

const createTaskRunsQueuedMergeReleaseIdx = `CREATE INDEX IF NOT EXISTS idx_task_runs_queued_merge_release ON task_runs(id) WHERE ` + queuedMergeRelease

// SQLiteStore is a TaskRunStore backed by a SQLite database using the
// pure-Go modernc.org/sqlite driver (no CGO required). The full TaskRun is
// marshalled as JSON into the content_json column, which is the source of
// truth on read; the other columns are promoted copies of a subset of
// fields used purely as query keys.
type SQLiteStore struct {
	db     *sql.DB
	logger *slog.Logger
}

type storedTaskRun struct {
	TaskRun
	// JSON encoding compacts RawMessage values. Store command result lines as
	// bytes so whitespace and escaping survive a round trip through SQLite.
	RawResultLine []byte `json:"raw_result_line,omitempty"`
}

func encodeStoredTaskRun(tr *TaskRun) ([]byte, error) {
	if !tr.Shadow || tr.CurrentEngine != engine.CommandName || tr.Result == nil || len(tr.Result.RawResult) == 0 {
		return json.Marshal(tr)
	}
	stored := storedTaskRun{TaskRun: *tr, RawResultLine: tr.Result.RawResult}
	result := *tr.Result
	result.RawResult = nil
	stored.Result = &result
	return json.Marshal(stored)
}

func decodeStoredTaskRun(data []byte) (*TaskRun, error) {
	var stored storedTaskRun
	if err := json.Unmarshal(data, &stored); err != nil {
		return nil, err
	}
	if stored.Result != nil && len(stored.RawResultLine) != 0 {
		stored.Result.RawResult = stored.RawResultLine
	}
	return &stored.TaskRun, nil
}

// NewSQLiteStore opens (or creates) a SQLite database at the given path and
// runs auto-migration to ensure the task_runs table exists. Use ":memory:"
// for an in-memory database (useful for tests).
func NewSQLiteStore(ctx context.Context, path string, logger *slog.Logger) (*SQLiteStore, error) {
	// Apply the timeout on every connection, including replacements opened by database/sql.
	options := url.Values{"_txlock": {"immediate"}, "_pragma": {"busy_timeout=5000"}}
	dsn := url.URL{Scheme: "file", Path: path, OmitHost: true, RawQuery: options.Encode()}
	if path == ":memory:" {
		dsn.Path, dsn.Opaque = "", ":memory:"
	}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, fmt.Errorf("opening sqlite database: %w", err)
	}

	// SQLite allows only one writer at a time. database/sql's connection
	// pool would otherwise hand concurrent callers separate connections
	// that contend for the single write lock and fail fast with
	// SQLITE_BUSY, so every operation is serialised through one connection.
	db.SetMaxOpenConns(1)

	// Enable WAL mode for better concurrent read performance.
	if _, err := db.ExecContext(ctx, "PRAGMA journal_mode=WAL"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("setting wal mode: %w", err)
	}

	store := &SQLiteStore{db: db, logger: logger}
	if err := store.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("running migrations: %w", err)
	}

	return store, nil
}

// migrate creates the task_runs table and indices if they do not already exist.
func (s *SQLiteStore) migrate(ctx context.Context) error {
	stmts := []string{
		createTaskRunsTable,
		createTaskRunsIdempotencyIdx,
		createTaskRunsTicketIdx,
		createTaskRunsStateIdx,
		createTaskRunsMergeReleaseWorkIdx,
		createTaskRunsRecoveringMergeReleaseIdx,
		createTaskRunsQueuedMergeReleaseIdx,
		createReviewNoticesTable,
		createReviewNoticeClaimsTable,
		createDeclinedReviewCommentsTable,
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("executing migration: %w", err)
		}
	}
	return nil
}

// Claim inserts the admission record in a single SQLite write statement.
func (s *SQLiteStore) Claim(ctx context.Context, tr *TaskRun, maxActive int) (bool, error) {
	return claimTaskRun(ctx, s.db, tr, maxActive)
}

func claimTaskRun(ctx context.Context, executor taskRunExecutor, tr *TaskRun, maxActive int) (bool, error) {
	claim := *tr
	claim.Claimed = true
	content, err := json.Marshal(&claim)
	if err != nil {
		return false, fmt.Errorf("marshalling task run %q: %w", tr.ID, err)
	}

	// The promoted timestamp has second precision. Read the fractional part
	// from the JSON to order legacy rows updated in the same second.
	// Keep legacy approval holds reserved against new work while allowing
	// them to reclaim capacity one at a time.
	result, err := executor.ExecContext(ctx, `
		WITH active AS (
			SELECT ticket_id, idempotency_key, content_json FROM task_runs AS run
			WHERE id != ? AND state NOT IN ('Succeeded', 'TimedOut')
			  AND (state != 'Failed' OR json_extract(content_json, '$.retry_count') < json_extract(content_json, '$.max_retries'))
			  AND json_extract(content_json, '$.shadow') IS NOT 1
			  AND NOT (? = 'NeedsHuman' AND state = 'NeedsHuman'
			           AND COALESCE(json_extract(content_json, '$.approval_gate_type'), '') IN ('continuation', 'pre_merge')
			           AND json_extract(content_json, '$.claimed') IS NOT 1)
			  AND (state NOT IN ('Queued', 'NeedsHuman') OR json_extract(content_json, '$.claimed') = 1
			       OR (job_name != '' AND (state = 'NeedsHuman' OR json_extract(content_json, '$.review_pr_url') != '')))
			  AND (NULLIF(json_extract(content_json, '$.tournament_id'), '') IS NOT NULL OR id = (
				SELECT latest.id FROM task_runs AS latest
				WHERE latest.idempotency_key = run.idempotency_key
				ORDER BY latest.updated_at DESC,
					CASE WHEN substr(json_extract(latest.content_json, '$.updated_at'), 20, 1) = '.'
						THEN CAST(substr(json_extract(latest.content_json, '$.updated_at'), 20) AS REAL)
						ELSE 0 END DESC,
					latest.id DESC
				LIMIT 1
			  ))
		)
		INSERT INTO task_runs (id, idempotency_key, ticket_id, state, job_name, content_json, created_at, updated_at)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?
		WHERE (SELECT COUNT(*) FROM active) < ?
		  AND NOT EXISTS (
			SELECT 1 FROM active
			WHERE CASE
				WHEN ? IN ('incident-triage', 'review')
					THEN json_extract(content_json, '$.use_case') = ? AND idempotency_key = ?
				WHEN json_extract(content_json, '$.use_case') IN ('incident-triage', 'review')
					THEN 0
				ELSE COALESCE(NULLIF(json_extract(content_json, '$.parent_ticket_id'), ''), ticket_id) = ?
			END
			OR (? != '' AND json_extract(content_json, '$.concurrency_key') = ?)
		  )
		ON CONFLICT(id) DO UPDATE SET
			job_name = excluded.job_name,
			content_json = excluded.content_json,
			updated_at = excluded.updated_at
		WHERE task_runs.state = 'NeedsHuman' AND excluded.state = 'NeedsHuman'
		  AND task_runs.ticket_id = excluded.ticket_id
		  AND task_runs.idempotency_key = excluded.idempotency_key`,
		tr.ID, string(tr.State), tr.ID, tr.IdempotencyKey, tr.TicketID, string(tr.State), tr.JobName, string(content),
		tr.CreatedAt.UTC().Format(time.RFC3339), tr.UpdatedAt.UTC().Format(time.RFC3339),
		maxActive, tr.UseCase, tr.UseCase, tr.IdempotencyKey, storyID(tr), tr.ConcurrencyKey, tr.ConcurrencyKey)
	if err != nil {
		return false, fmt.Errorf("claiming task run %q: %w", tr.ID, err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("checking claim for task run %q: %w", tr.ID, err)
	}
	tr.Claimed = rows == 1
	return tr.Claimed, nil
}

// A shadow rejection without a selected engine never reserved a launch.
const shadowIntakeFailure = `state = 'Failed' AND job_name = ''
	AND json_extract(content_json, '$.shadow') IS 1
	AND json_extract(content_json, '$.current_engine') IS ''`

// ShadowTicketClaimed reports whether a shadow ticket already has a reservation or a run.
func (s *SQLiteStore) ShadowTicketClaimed(ctx context.Context, id string) (bool, error) {
	var exists bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_runs WHERE id = ? AND NOT (`+shadowIntakeFailure+`))`, id).Scan(&exists); err != nil {
		return false, fmt.Errorf("checking task run %q: %w", id, err)
	}
	return exists, nil
}

const insertTaskRun = `INSERT INTO task_runs (id, idempotency_key, ticket_id, state, job_name, content_json, created_at, updated_at)
	SELECT ?, ?, ?, ?, ?, ?, ?, ? WHERE true`

const updateTaskRun = `DO UPDATE SET
	idempotency_key = excluded.idempotency_key,
	ticket_id = excluded.ticket_id,
	state = excluded.state,
	job_name = excluded.job_name,
	content_json = excluded.content_json,
	updated_at = excluded.updated_at`

// ReserveShadow claims the ticket atomically and can replace a recorded intake failure.
func (s *SQLiteStore) ReserveShadow(ctx context.Context, tr *TaskRun) (bool, error) {
	result, err := writeTaskRun(ctx, s.db, tr, insertTaskRun+` ON CONFLICT(id) `+updateTaskRun+`, created_at = excluded.created_at WHERE `+shadowIntakeFailure)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("counting reserved task runs: %w", err)
	}
	return count == 1, nil
}

// Save persists a TaskRun by upserting its row, keyed by ID.
func (s *SQLiteStore) Save(ctx context.Context, tr *TaskRun) error {
	return saveTaskRun(ctx, s.db, tr)
}

// SaveIfState compares and writes the persisted state atomically.
func (s *SQLiteStore) SaveIfState(ctx context.Context, tr *TaskRun, expected State) (bool, error) {
	return saveTaskRunIfState(ctx, s.db, tr, expected)
}

func saveTaskRunIfState(ctx context.Context, executor taskRunExecutor, tr *TaskRun, expected State) (bool, error) {
	query := insertTaskRun + ` ON CONFLICT(id) DO NOTHING`
	var conditions []any
	if expected != "" {
		if tr == nil {
			return false, fmt.Errorf("cannot save nil task run")
		}
		query = insertTaskRun + ` AND EXISTS (SELECT 1 FROM task_runs WHERE id = ?)
			ON CONFLICT(id) ` + updateTaskRun + ` WHERE task_runs.state = ?`
		conditions = []any{tr.ID, expected}
	}
	result, err := writeTaskRun(ctx, executor, tr, query, conditions...)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected == 1, err
}

// UpdateIfState serialises the update with writes from other store handles.
func (s *SQLiteStore) UpdateIfState(ctx context.Context, id string, expected State, update func(*TaskRun) (bool, error)) (*TaskRun, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	run, err := get(ctx, tx, id)
	if err != nil || run.State != expected {
		return run, err
	}
	changed, err := update(run)
	if err != nil || !changed {
		return run, err
	}
	if err := saveTaskRun(ctx, tx, run); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return run, nil
}

type taskRunExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func saveTaskRun(ctx context.Context, executor taskRunExecutor, tr *TaskRun) error {
	_, err := writeTaskRun(ctx, executor, tr, insertTaskRun+` ON CONFLICT(id) `+updateTaskRun)
	return err
}

func writeTaskRun(ctx context.Context, executor taskRunExecutor, tr *TaskRun, query string, conditions ...any) (sql.Result, error) {
	if tr == nil {
		return nil, fmt.Errorf("cannot save nil task run")
	}

	contentJSON, err := encodeStoredTaskRun(tr)
	if err != nil {
		return nil, fmt.Errorf("marshalling task run %q: %w", tr.ID, err)
	}

	args := []any{
		tr.ID,
		tr.IdempotencyKey,
		tr.TicketID,
		string(tr.State),
		tr.JobName,
		string(contentJSON),
		tr.CreatedAt.UTC().Format(time.RFC3339),
		tr.UpdatedAt.UTC().Format(time.RFC3339),
	}
	result, err := executor.ExecContext(ctx, query, append(args, conditions...)...)
	if err != nil {
		return nil, fmt.Errorf("writing task run %q: %w", tr.ID, err)
	}
	return result, nil
}

// Get retrieves a TaskRun by ID. Returns an error if not found.
func (s *SQLiteStore) Get(ctx context.Context, id string) (*TaskRun, error) {
	return get(ctx, s.db, id)
}

type sqlQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func get(ctx context.Context, db sqlQuerier, id string) (*TaskRun, error) {
	var contentJSON []byte
	err := db.QueryRowContext(ctx, `SELECT content_json FROM task_runs WHERE id = ?`, id).Scan(&contentJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("task run %q not found: %w", id, err)
	}
	if err != nil {
		return nil, fmt.Errorf("querying task run %q: %w", id, err)
	}

	tr, err := decodeStoredTaskRun(contentJSON)
	if err != nil {
		return nil, fmt.Errorf("unmarshalling task run %q: %w", id, err)
	}
	return tr, nil
}

// List returns all stored TaskRuns in no guaranteed order.
func (s *SQLiteStore) List(ctx context.Context) ([]*TaskRun, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT content_json FROM task_runs`)
	if err != nil {
		return nil, fmt.Errorf("listing task runs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	return s.scanTaskRuns(rows)
}

// ListMergeReleaseWork returns releases and origins requiring another poll.
func (s *SQLiteStore) ListMergeReleaseWork(ctx context.Context) ([]*TaskRun, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT content_json FROM task_runs WHERE (`+mergeReleaseWork+`) OR (`+queuedMergeRelease+`) OR (`+recoveringMergeRelease+`)`)
	if err != nil {
		return nil, fmt.Errorf("listing pending merge release work: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return s.scanTaskRuns(rows)
}

// ListByTicketID returns all TaskRuns with the given ticket ID.
func (s *SQLiteStore) ListByTicketID(ctx context.Context, ticketID string) ([]*TaskRun, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT content_json FROM task_runs WHERE ticket_id = ?`, ticketID)
	if err != nil {
		return nil, fmt.Errorf("listing task runs for ticket %q: %w", ticketID, err)
	}
	defer func() { _ = rows.Close() }()

	return s.scanTaskRuns(rows)
}

// Close closes the underlying database connection.
func (s *SQLiteStore) Close() error {
	return s.db.Close()
}

// scanTaskRuns reads rows from a query and deserialises them into TaskRun values.
func (s *SQLiteStore) scanTaskRuns(rows *sql.Rows) ([]*TaskRun, error) {
	var result []*TaskRun
	for rows.Next() {
		var contentJSON []byte
		if err := rows.Scan(&contentJSON); err != nil {
			return nil, fmt.Errorf("scanning task run row: %w", err)
		}

		tr, err := decodeStoredTaskRun(contentJSON)
		if err != nil {
			s.logger.Warn("skipping undeserialisable task run", "error", err)
			continue
		}
		result = append(result, tr)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating task run rows: %w", err)
	}
	return result, nil
}
