package taskrun

import (
	"context"
	"encoding/json"
	"fmt"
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

// UpdateMergeReleaseTrain atomically updates a destination in the memory store.
func (m *MemoryStore) UpdateMergeReleaseTrain(_ context.Context, destination MergeReleaseDestination, update MergeReleaseTrainUpdate) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var runs []*TaskRun
	for _, run := range m.store {
		if run.MergeRelease != nil && !run.MergeRelease.hasDestination() {
			return fmt.Errorf("unreadable release %q has no destination", run.ID)
		}
		if belongsToMergeReleaseTrain(run, destination) {
			if run.MergeRelease != nil && !readableRelease(run, run.ID, run.State) {
				return fmt.Errorf("unreadable release %q blocks destination %q", run.ID, destination.TargetBranch)
			}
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

func belongsToMergeReleaseTrain(run *TaskRun, destination MergeReleaseDestination) bool {
	if run.MergeRelease != nil {
		return run.MergeRelease.Request.Destination() == destination
	}
	return run.VerifiedMergeRequest != nil && run.VerifiedMergeRequest.Destination() == destination
}

// UpdateMergeReleaseTrain serialises selection and writes across SQLite handles.
func (s *SQLiteStore) UpdateMergeReleaseTrain(ctx context.Context, destination MergeReleaseDestination, update MergeReleaseTrainUpdate) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// A release with no valid destination cannot be scoped safely.
	rows, err := tx.QueryContext(ctx, `SELECT id, content_json, 0, '' FROM task_runs
	WHERE json_extract(content_json, '$.verified_merge_request.backend') = ?1
	  AND json_extract(content_json, '$.verified_merge_request.instance') = ?2
	  AND json_extract(content_json, '$.verified_merge_request.project_id') = ?3
	  AND json_extract(content_json, '$.verified_merge_request.target_branch') = ?4
	UNION ALL
	SELECT id, content_json, 1, state FROM task_runs
	WHERE (json_extract(content_json, '$.merge_release') IS NOT NULL OR id LIKE 'release-%') AND (
		(json_extract(content_json, '$.merge_release.request.backend') = ?1
		 AND json_extract(content_json, '$.merge_release.request.instance') = ?2
		 AND json_extract(content_json, '$.merge_release.request.project_id') = ?3
		 AND json_extract(content_json, '$.merge_release.request.target_branch') = ?4)
		OR json_type(content_json, '$.merge_release.request.backend') IS NOT 'text'
		OR json_type(content_json, '$.merge_release.request.instance') IS NOT 'text'
		OR json_type(content_json, '$.merge_release.request.project_id') IS NOT 'integer'
		OR json_type(content_json, '$.merge_release.request.target_branch') IS NOT 'text'
		OR json_extract(content_json, '$.merge_release.request.backend') = ''
		OR json_extract(content_json, '$.merge_release.request.instance') = ''
		OR json_extract(content_json, '$.merge_release.request.project_id') <= 0
		OR json_extract(content_json, '$.merge_release.request.target_branch') = ''
	)`, destination.Backend, destination.Instance, destination.ProjectID, destination.TargetBranch)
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
	return run.MergeRelease != nil && run.MergeRelease.hasDestination() && !run.MergeRelease.MergedAt.IsZero() &&
		run.ID == id && run.State == state && (run.State == StateLaunching || run.State == StateRunning || run.IsTerminal())
}

func (release MergeRelease) hasDestination() bool {
	request := release.Request
	return request.Backend != "" && request.Instance != "" && request.ProjectID > 0 && request.TargetBranch != ""
}

// UnmarshalJSON rejects release rows without durable claim metadata.
func (release *MergeRelease) UnmarshalJSON(data []byte) error {
	type fields MergeRelease
	var decoded fields
	wire := struct {
		*fields
		JobFinalizerPending *bool `json:"job_finalizer_pending"`
	}{fields: &decoded}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	value := MergeRelease(decoded)
	if !value.hasDestination() || value.MergedAt.IsZero() || value.ClaimedAt.IsZero() ||
		value.Request.URL == "" || value.Request.Number <= 0 || value.SHA == "" || wire.JobFinalizerPending == nil {
		return fmt.Errorf("merge release row is missing claim metadata")
	}
	value.JobFinalizerPending = *wire.JobFinalizerPending
	*release = value
	return nil
}
