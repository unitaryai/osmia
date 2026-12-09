package callback

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/workspacescan"
	"github.com/unitaryai/osmia/pkg/engine"
)

func TestFindingsOf(t *testing.T) {
	tests := []struct {
		name         string
		result       *engine.TaskResult
		maxBytes     int
		wantFindings string
		wantErr      string
	}{
		{
			name:         "valid structured output is passed through unchanged",
			result:       &engine.TaskResult{RawStructured: json.RawMessage(`{"items":[{"line":3,"note":"x"}],"custom":true}`)},
			maxBytes:     1024,
			wantFindings: `{"items":[{"line":3,"note":"x"}],"custom":true}`,
		},
		{
			name:         "output of exactly the limit is sent",
			result:       &engine.TaskResult{RawStructured: json.RawMessage(`[1,2]`)},
			maxBytes:     5,
			wantFindings: `[1,2]`,
		},
		{
			name:     "output over the limit is dropped",
			result:   &engine.TaskResult{RawStructured: json.RawMessage(`[1,2,3]`)},
			maxBytes: 5,
			wantErr:  "the agent's structured output is 7 bytes, more than the limit of 5",
		},
		{
			name:     "invalid JSON is dropped",
			result:   &engine.TaskResult{RawStructured: json.RawMessage(`{"items":`)},
			maxBytes: 1024,
			wantErr:  findingsInvalid,
		},
		{
			name:     "no result",
			maxBytes: 1024,
			wantErr:  findingsMissing,
		},
		{
			name:     "a result without structured output",
			result:   &engine.TaskResult{Success: true, Summary: "done"},
			maxBytes: 1024,
			wantErr:  findingsMissing,
		},
		{
			name:     "structured output that is null",
			result:   &engine.TaskResult{RawStructured: json.RawMessage(` null `)},
			maxBytes: 1024,
			wantErr:  findingsMissing,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			findings, findingsErr := findingsOf(tt.result, tt.maxBytes)

			assert.Equal(t, tt.wantErr, findingsErr)
			if tt.wantFindings == "" {
				assert.Nil(t, findings)
				return
			}
			assert.JSONEq(t, tt.wantFindings, string(findings))
		})
	}
}

func TestNewPayload(t *testing.T) {
	ended := time.Date(2026, 12, 7, 10, 30, 0, 0, time.FixedZone("CET", 3600))
	tr := &taskrun.TaskRun{ID: "tr-1", TicketID: "TICKET-1", UpdatedAt: ended}
	result := &engine.TaskResult{
		Success:         false,
		Summary:         "could not finish",
		RawStructured:   json.RawMessage(`{"items":[]}`),
		CostEstimateUSD: 0.42,
		TokenUsage:      &engine.TokenUsage{InputTokens: 1200, OutputTokens: 340},
	}

	payload := newPayload(tr, StatusFailed, result, "agent reported failure: could not finish", 1024)
	body, err := json.Marshal(payload)
	require.NoError(t, err)

	assert.JSONEq(t, `{
		"version": 1,
		"task_id": "TICKET-1",
		"task_run_id": "tr-1",
		"status": "failed",
		"reason": "agent reported failure: could not finish",
		"summary": "could not finish",
		"findings": {"items": []},
		"usage": {"cost_usd": 0.42, "input_tokens": 1200, "output_tokens": 340},
		"ended_at": "2026-12-07T09:30:00Z"
	}`, string(body))
}

func TestNewPayloadWithoutFindingsSendsNullAndAReason(t *testing.T) {
	tr := &taskrun.TaskRun{ID: "tr-1", TicketID: "TICKET-1"}

	body, err := json.Marshal(newPayload(tr, StatusTimedOut, nil, "", 1024))
	require.NoError(t, err)

	assert.True(t, strings.Contains(string(body), `"findings":null`), string(body))
	assert.Contains(t, string(body), `"findings_error":"`+findingsMissing+`"`)
	assert.NotContains(t, string(body), `"summary"`)
	assert.NotContains(t, string(body), `"reason"`)
}

func TestEndedStatus(t *testing.T) {
	tests := []struct {
		name             string
		state            taskrun.State
		deadlineExceeded bool
		cancelled        bool
		want             Status
		wantEnded        bool
	}{
		{name: "succeeded", state: taskrun.StateSucceeded, want: StatusSucceeded, wantEnded: true},
		{name: "failed", state: taskrun.StateFailed, want: StatusFailed, wantEnded: true},
		{name: "failed at the deadline", state: taskrun.StateFailed, deadlineExceeded: true, want: StatusTimedOut, wantEnded: true},
		{name: "timed out", state: taskrun.StateTimedOut, want: StatusTimedOut, wantEnded: true},
		{name: "cancelled", state: taskrun.StateFailed, cancelled: true, want: StatusCancelled, wantEnded: true},
		{name: "cancelled after an attempt hit the deadline", state: taskrun.StateFailed, deadlineExceeded: true, cancelled: true, want: StatusCancelled, wantEnded: true},
		{name: "queued", state: taskrun.StateQueued},
		{name: "running", state: taskrun.StateRunning},
		{name: "running after an attempt hit the deadline", state: taskrun.StateRunning, deadlineExceeded: true},
		{name: "retrying", state: taskrun.StateRetrying},
		{name: "needs a human", state: taskrun.StateNeedsHuman},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, ended := EndedStatus(&taskrun.TaskRun{State: tt.state, DeadlineExceeded: tt.deadlineExceeded, Cancelled: tt.cancelled})

			assert.Equal(t, tt.wantEnded, ended)
			assert.Equal(t, tt.want, status)
		})
	}
}

// TestNewPayloadUsageIsTheLatestAttempts checks that usage comes from the
// latest attempt's result only. TaskRun.CostUSD is not reset between
// attempts, so reading it would pair an earlier attempt's cost with this
// attempt's tokens.
func TestNewPayloadUsageIsTheLatestAttempts(t *testing.T) {
	tr := &taskrun.TaskRun{ID: "tr-1", TicketID: "TICKET-1", CostUSD: 0.9}
	tests := []struct {
		name   string
		result *engine.TaskResult
		want   Usage
	}{
		{name: "no result", want: Usage{}},
		{name: "result without cost", result: &engine.TaskResult{Summary: "done"}, want: Usage{}},
		{
			name: "result with cost",
			result: &engine.TaskResult{
				CostEstimateUSD: 0.12,
				TokenUsage:      &engine.TokenUsage{InputTokens: 10, OutputTokens: 5},
			},
			want: Usage{CostUSD: 0.12, InputTokens: 10, OutputTokens: 5},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload := newPayload(tr, StatusFailed, tt.result, "", 1024)

			assert.Equal(t, tt.want, payload.Usage)
		})
	}
}

func TestNewPayloadWorkspaceScan(t *testing.T) {
	tests := []struct {
		name string
		tr   *taskrun.TaskRun
		want string
	}{
		{
			name: "a run that is not read_only has none",
			tr:   &taskrun.TaskRun{ID: "tr-1", ExecutionMode: engine.ModeClonePushMR},
			want: "",
		},
		{
			name: "a clean scan",
			tr: &taskrun.TaskRun{ID: "tr-1", ExecutionMode: engine.ModeReadOnly, WorkspaceScan: &workspacescan.Report{
				WithheldFiles: []workspacescan.WithheldFile{}, FlaggedLines: []workspacescan.FlaggedLine{},
			}},
			want: `{"complete": true, "approval_blocked": false, "withheld_files": [], "flagged_lines": [],
				"withheld_count": 0, "flagged_count": 0}`,
		},
		{
			name: "a withheld file and a flagged line",
			tr: &taskrun.TaskRun{ID: "tr-1", ExecutionMode: engine.ModeReadOnly, WorkspaceScan: &workspacescan.Report{
				WithheldFiles: []workspacescan.WithheldFile{{Path: "/context/a/.env", Rule: "osmia-secret-file"}},
				FlaggedLines:  []workspacescan.FlaggedLine{{Path: "/context/a/README.md", Line: 3, Rule: "osmia-injection-override"}},
				WithheldCount: 1,
				FlaggedCount:  1,
			}},
			want: `{"complete": false, "approval_blocked": true,
				"withheld_files": [{"path": "/context/a/.env", "rule": "osmia-secret-file"}],
				"flagged_lines": [{"path": "/context/a/README.md", "line": 3, "rule": "osmia-injection-override"}],
				"withheld_count": 1, "flagged_count": 1}`,
		},
		{
			name: "a read_only run whose scan never reported is incomplete",
			tr:   &taskrun.TaskRun{ID: "tr-1", ExecutionMode: engine.ModeReadOnly},
			want: `{"complete": false, "approval_blocked": true, "withheld_files": [], "flagged_lines": [],
				"withheld_count": 0, "flagged_count": 0, "error": "the run ended before the scan reported"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, err := json.Marshal(newPayload(tt.tr, StatusSucceeded, nil, "", 1024))
			require.NoError(t, err)
			var got struct {
				WorkspaceScan json.RawMessage `json:"workspace_scan"`
			}
			require.NoError(t, json.Unmarshal(body, &got))

			if tt.want == "" {
				assert.Empty(t, got.WorkspaceScan)
				return
			}
			assert.JSONEq(t, tt.want, string(got.WorkspaceScan))
		})
	}
}
