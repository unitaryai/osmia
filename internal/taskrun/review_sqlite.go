package taskrun

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const createReviewNoticesTable = `CREATE TABLE IF NOT EXISTS review_budget_notices (
	pr_url TEXT NOT NULL,
	destination TEXT NOT NULL,
	delivered BOOLEAN NOT NULL,
	PRIMARY KEY (pr_url, destination)
)`

const createReviewNoticeClaimsTable = `CREATE TABLE IF NOT EXISTS review_budget_notice_claims (
	pr_url TEXT NOT NULL,
	destination TEXT NOT NULL,
	expires_at INTEGER NOT NULL,
	PRIMARY KEY (pr_url, destination)
)`

const createDeclinedReviewCommentsTable = `CREATE TABLE IF NOT EXISTS declined_review_comments (
	pr_url TEXT NOT NULL,
	comment_id TEXT NOT NULL,
	PRIMARY KEY (pr_url, comment_id)
)`

// ClaimReview saves the revision claim in an immediate transaction.
func (s *SQLiteStore) ClaimReview(ctx context.Context, run *TaskRun, limit, maxActive int) (ReviewClaim, error) {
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
	saved, err := claimTaskRun(ctx, tx, run, maxActive)
	if err != nil {
		return ReviewClaim{}, err
	}
	if !saved {
		return ReviewClaim{}, ErrAdmissionBlocked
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

// DeliverReviewNotice claims a pending notice before posting outside SQLite.
func (s *SQLiteStore) DeliverReviewNotice(ctx context.Context, prURL, destination string, post func(context.Context) error) error {
	// A crashed sender leaves its notice pending for another attempt after the claim expires.
	const postTimeout = 10 * time.Second
	now := time.Now()
	expires := now.Add(time.Minute).UnixMilli()
	claimed, err := s.claimReviewNotice(ctx, prURL, destination, now.UnixMilli(), expires)
	if err != nil || !claimed {
		return err
	}

	postCtx, cancel := context.WithTimeout(ctx, postTimeout)
	postErr := post(postCtx)
	cancel()

	// Record a successful post or release a failed claim even if the request expired.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(postErr, s.finishReviewNotice(saveCtx, prURL, destination, expires, postErr == nil))
}

func (s *SQLiteStore) claimReviewNotice(ctx context.Context, prURL, destination string, now, expires int64) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO review_budget_notices VALUES (?, ?, FALSE)", prURL, destination); err != nil {
		return false, err
	}
	var delivered bool
	if err := tx.QueryRowContext(ctx, "SELECT delivered FROM review_budget_notices WHERE pr_url = ? AND destination = ?", prURL, destination).Scan(&delivered); err != nil || delivered {
		return false, err
	}
	claim, err := tx.ExecContext(ctx, `INSERT INTO review_budget_notice_claims VALUES (?, ?, ?)
		ON CONFLICT(pr_url, destination) DO UPDATE SET expires_at = excluded.expires_at
		WHERE expires_at <= ?`, prURL, destination, expires, now)
	if err != nil {
		return false, err
	}
	count, err := claim.RowsAffected()
	if err != nil {
		return false, err
	}
	if count == 0 {
		return false, fmt.Errorf("review budget notice delivery is already in progress")
	}
	return true, tx.Commit()
}

func (s *SQLiteStore) finishReviewNotice(ctx context.Context, prURL, destination string, expires int64, delivered bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, "DELETE FROM review_budget_notice_claims WHERE pr_url = ? AND destination = ? AND expires_at = ?", prURL, destination, expires)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return fmt.Errorf("review budget notice delivery claim expired")
	}
	if delivered {
		if _, err := tx.ExecContext(ctx, "UPDATE review_budget_notices SET delivered = TRUE WHERE pr_url = ? AND destination = ?", prURL, destination); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RecordDeclinedReviewComments persists comment IDs that will never be dispatched.
func (s *SQLiteStore) RecordDeclinedReviewComments(ctx context.Context, prURL string, ids []string) error {
	data, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO declined_review_comments
		SELECT ?, value FROM json_each(?)`, prURL, string(data))
	return err
}

// DeclinedReviewComments returns the permanently declined comment IDs for a PR.
func (s *SQLiteStore) DeclinedReviewComments(ctx context.Context, prURL string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT comment_id FROM declined_review_comments WHERE pr_url = ?", prURL)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
