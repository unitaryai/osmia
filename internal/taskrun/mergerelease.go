package taskrun

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ObservedMerge is the SHA and SCM merge time recorded on a verified origin.
type ObservedMerge struct {
	SHA      string    `json:"sha"`
	MergedAt time.Time `json:"merged_at"`
}

// MergeReleaseDestination identifies a branch in one SCM project.
type MergeReleaseDestination struct {
	Backend      string
	Instance     string
	ProjectID    int64
	TargetBranch string
}

// Destination returns the verified branch identity for a release train.
func (request VerifiedMergeRequest) Destination() MergeReleaseDestination {
	return MergeReleaseDestination{request.Backend, request.Instance, request.ProjectID, request.TargetBranch}
}

// MergeReleaseTrainUpdate selects changes from the destination's origins and releases.
// It returns updated runs and, optionally, a new release claim.
type MergeReleaseTrainUpdate func(runs []*TaskRun) (updates []*TaskRun, claim *TaskRun, err error)

func (d MergeReleaseDestination) projectKey() string {
	return fmt.Sprintf("%s/%s/%d/!", d.Backend, d.Instance, d.ProjectID)
}

// UpdateMergeReleaseTrain atomically updates a destination in the memory store.
func (m *MemoryStore) UpdateMergeReleaseTrain(_ context.Context, destination MergeReleaseDestination, update MergeReleaseTrainUpdate) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var runs []*TaskRun
	for _, run := range m.store {
		if belongsToMergeReleaseTrain(run, destination, m.store) {
			snapshot := *run
			runs = append(runs, &snapshot)
		}
	}
	updates, claim, err := update(runs)
	if err != nil {
		return err
	}
	if claim != nil {
		if _, exists := m.store[claim.ID]; exists {
			return fmt.Errorf("merge release claim %q already exists", claim.ID)
		}
		m.store[claim.ID] = claim
	}
	for _, run := range updates {
		m.store[run.ID] = run
	}
	return nil
}

func belongsToMergeReleaseTrain(run *TaskRun, destination MergeReleaseDestination, store map[string]*TaskRun) bool {
	if run.MergeRelease == nil {
		return run.VerifiedMergeRequest != nil && run.VerifiedMergeRequest.Destination() == destination
	}
	if request := run.MergeRelease.Request; request != nil {
		return request.Destination() == destination
	}
	if origin := store[run.MergeRelease.OriginID]; origin != nil && origin.VerifiedMergeRequest != nil {
		return origin.VerifiedMergeRequest.Destination() == destination
	}
	// Older claims without a recoverable target must be visible to the whole project.
	return strings.HasPrefix(run.IdempotencyKey, destination.projectKey())
}

// UpdateMergeReleaseTrain serialises selection and writes across SQLite handles.
func (s *SQLiteStore) UpdateMergeReleaseTrain(ctx context.Context, destination MergeReleaseDestination, update MergeReleaseTrainUpdate) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `WITH origins AS (
		SELECT id, content_json FROM task_runs
		WHERE json_extract(content_json, '$.verified_merge_request.backend') = ?
		  AND json_extract(content_json, '$.verified_merge_request.instance') = ?
		  AND json_extract(content_json, '$.verified_merge_request.project_id') = ?
		  AND json_extract(content_json, '$.verified_merge_request.target_branch') = ?
	)
	SELECT id, content_json, 0, '' FROM origins
	UNION ALL
	SELECT runs.id, runs.content_json, 1, runs.state FROM task_runs runs
	LEFT JOIN task_runs origin ON origin.id = json_extract(runs.content_json, '$.merge_release.origin_id')
	WHERE (json_extract(runs.content_json, '$.merge_release') IS NOT NULL OR runs.id LIKE 'release-%') AND (
		(json_extract(runs.content_json, '$.merge_release.request.backend') = ?
		 AND json_extract(runs.content_json, '$.merge_release.request.instance') = ?
		 AND json_extract(runs.content_json, '$.merge_release.request.project_id') = ?
		 AND json_extract(runs.content_json, '$.merge_release.request.target_branch') = ?)
		OR origin.id IN (SELECT id FROM origins)
		OR (substr(runs.idempotency_key, 1, length(?)) = ? AND COALESCE(
			CASE WHEN json_type(runs.content_json, '$.merge_release.request.target_branch') = 'text'
				THEN json_extract(runs.content_json, '$.merge_release.request.target_branch') END,
			json_extract(origin.content_json, '$.verified_merge_request.target_branch'), ?
		) = ?)
	)`, destination.Backend, destination.Instance, destination.ProjectID, destination.TargetBranch,
		destination.Backend, destination.Instance, destination.ProjectID, destination.TargetBranch,
		destination.projectKey(), destination.projectKey(), destination.TargetBranch, destination.TargetBranch)
	if err != nil {
		return fmt.Errorf("reading merge release train: %w", err)
	}
	var runs []*TaskRun
	for rows.Next() {
		var id string
		var raw []byte
		var release bool
		var state State
		if err := rows.Scan(&id, &raw, &release, &state); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scanning merge release train: %w", err)
		}
		var run TaskRun
		if err := json.Unmarshal(raw, &run); err != nil || (release && !readableRelease(&run, id, state)) {
			if release {
				_ = rows.Close()
				return fmt.Errorf("unreadable release %q blocks destination %q", id, destination.TargetBranch)
			}
			s.logger.WarnContext(ctx, "unreadable merge release origin", "task_run_id", id)
			continue
		}
		if release && run.MergeRelease.Request != nil && run.MergeRelease.Request.Destination() != destination {
			continue
		}
		runs = append(runs, &run)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	updates, claim, err := update(runs)
	if err != nil || (len(updates) == 0 && claim == nil) {
		return err
	}
	if claim != nil {
		saved, err := save(ctx, tx, claim, "", true)
		if err != nil {
			return err
		}
		if !saved {
			return fmt.Errorf("merge release claim %q already exists", claim.ID)
		}
	}
	for _, run := range updates {
		if _, err := save(ctx, tx, run, "", false); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func readableRelease(run *TaskRun, id string, state State) bool {
	return run.MergeRelease != nil && run.ID == id && run.State == state &&
		(run.State == StateQueued || run.State == StateLaunching || run.State == StateRunning || run.IsTerminal())
}
