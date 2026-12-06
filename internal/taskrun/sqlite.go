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
	OR (state IN ('Queued', 'Launching') AND json_extract(content_json, '$.merge_release') IS NOT NULL)`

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

// NewSQLiteStore opens (or creates) a SQLite database at the given path and
// runs auto-migration to ensure the task_runs table exists. Use ":memory:"
// for an in-memory database (useful for tests).
func NewSQLiteStore(ctx context.Context, path string, logger *slog.Logger) (*SQLiteStore, error) {
	dsn := url.URL{Scheme: "file", Path: path, OmitHost: true, RawQuery: "_txlock=immediate"}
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

	// Give concurrent callers a busy timeout so they queue and retry on
	// SQLITE_BUSY rather than failing immediately.
	if _, err := db.ExecContext(ctx, "PRAGMA busy_timeout=5000"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("setting busy timeout: %w", err)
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
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("executing migration: %w", err)
		}
	}
	return nil
}

// Save persists a TaskRun by upserting its row, keyed by ID.
func (s *SQLiteStore) Save(ctx context.Context, tr *TaskRun) error {
	_, err := save(ctx, s.db, tr, "", false)
	return err
}

// SaveIfState compares and writes the persisted state atomically.
func (s *SQLiteStore) SaveIfState(ctx context.Context, tr *TaskRun, expected State) (bool, error) {
	return save(ctx, s.db, tr, expected, true)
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
	if _, err := save(ctx, tx, run, "", false); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return run, nil
}

type sqlExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func save(ctx context.Context, db sqlExecutor, tr *TaskRun, expected State, conditional bool) (bool, error) {
	if tr == nil {
		return false, fmt.Errorf("cannot save nil task run")
	}

	contentJSON, err := json.Marshal(tr)
	if err != nil {
		return false, fmt.Errorf("marshalling task run %q: %w", tr.ID, err)
	}

	result, err := db.ExecContext(ctx,
		`INSERT INTO task_runs (id, idempotency_key, ticket_id, state, job_name, content_json, created_at, updated_at)
		 SELECT ?, ?, ?, ?, ?, ?, ?, ?
		 WHERE NOT ? OR ? = '' OR EXISTS (SELECT 1 FROM task_runs WHERE id = ?)
		 ON CONFLICT(id) DO UPDATE SET
			idempotency_key = excluded.idempotency_key,
			ticket_id = excluded.ticket_id,
			state = excluded.state,
			job_name = excluded.job_name,
			content_json = excluded.content_json,
			updated_at = excluded.updated_at
		 WHERE NOT ? OR task_runs.state = NULLIF(?, '')`,
		tr.ID,
		tr.IdempotencyKey,
		tr.TicketID,
		string(tr.State),
		tr.JobName,
		string(contentJSON),
		tr.CreatedAt.UTC().Format(time.RFC3339),
		tr.UpdatedAt.UTC().Format(time.RFC3339),
		conditional, expected, tr.ID,
		conditional, expected,
	)
	if err != nil {
		return false, fmt.Errorf("upserting task run %q: %w", tr.ID, err)
	}
	affected, err := result.RowsAffected()
	return affected == 1, err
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

	var tr TaskRun
	if err := json.Unmarshal(contentJSON, &tr); err != nil {
		return nil, fmt.Errorf("unmarshalling task run %q: %w", id, err)
	}
	return &tr, nil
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

		var tr TaskRun
		if err := json.Unmarshal(contentJSON, &tr); err != nil {
			s.logger.Warn("skipping undeserialisable task run", "error", err)
			continue
		}
		result = append(result, &tr)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating task run rows: %w", err)
	}
	return result, nil
}
