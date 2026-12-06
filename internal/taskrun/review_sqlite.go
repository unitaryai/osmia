package taskrun

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

const createReviewNoticesTable = `CREATE TABLE IF NOT EXISTS review_budget_notices (
	pr_url TEXT NOT NULL,
	destination TEXT NOT NULL,
	delivered BOOLEAN NOT NULL,
	PRIMARY KEY (pr_url, destination)
)`

// ClaimReview saves the revision claim in an immediate transaction.
func (s *SQLiteStore) ClaimReview(ctx context.Context, run *TaskRun, limit int) (ReviewClaim, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ReviewClaim{}, fmt.Errorf("beginning revision claim: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, "SELECT content_json FROM task_runs WHERE json_extract(content_json, '$.review_pr_url') = ?", run.ReviewPRURL)
	if err != nil {
		return ReviewClaim{}, fmt.Errorf("reading revision history: %w", err)
	}
	runs, err := s.scanTaskRuns(rows)
	_ = rows.Close()
	if err != nil {
		return ReviewClaim{}, err
	}
	claim, err := checkReviewClaim(runs, run, limit)
	if err != nil || claim.Exhausted != nil {
		return claim, err
	}
	if err := saveTaskRun(ctx, tx, run); err != nil {
		return ReviewClaim{}, err
	}
	return claim, tx.Commit()
}

// BeginReviewSubmission records that a live claim may reach Kubernetes.
func (s *SQLiteStore) BeginReviewSubmission(ctx context.Context, id string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE task_runs
		SET content_json = json_set(content_json, '$.review_submission_started', json('true'))
		WHERE id = ? AND state = ? AND NOT COALESCE(json_extract(content_json, '$.review_submission_started'), FALSE)`, id, StateQueued)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

// ResolveReviewClaim changes a queued claim once.
func (s *SQLiteStore) ResolveReviewClaim(ctx context.Context, id string, from, state State, released bool) (*TaskRun, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var data []byte
	err = tx.QueryRowContext(ctx, "SELECT content_json FROM task_runs WHERE id = ? AND state = ?", id, from).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var tr TaskRun
	if err := json.Unmarshal(data, &tr); err != nil {
		return nil, err
	}
	tr.resolveReview(state, released)
	if err := saveTaskRun(ctx, tx, &tr); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &tr, nil
}

// DeliverReviewNotice commits the pending state before sending a notice.
// An immediate transaction serialises senders for a pending destination.
func (s *SQLiteStore) DeliverReviewNotice(ctx context.Context, prURL, destination string, delivered bool, post func(context.Context) error) error {
	if _, err := s.db.ExecContext(ctx, "INSERT OR IGNORE INTO review_budget_notices VALUES (?, ?, ?)", prURL, destination, delivered); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := tx.QueryRowContext(ctx, "SELECT delivered FROM review_budget_notices WHERE pr_url = ? AND destination = ?", prURL, destination).Scan(&delivered); err != nil {
		return err
	}
	if delivered {
		return nil
	}
	if err := post(ctx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE review_budget_notices SET delivered = TRUE WHERE pr_url = ? AND destination = ?", prURL, destination); err != nil {
		return err
	}
	return tx.Commit()
}
