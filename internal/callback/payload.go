package callback

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/workspacescan"
	"github.com/unitaryai/osmia/pkg/engine"
)

// PayloadVersion is the version of the Payload format. It changes only when
// a field is removed or changes meaning; fields can be added without it
// changing, so receivers must ignore fields they do not know.
const PayloadVersion = 1

// Payload is the JSON body of a callback.
type Payload struct {
	// Version is PayloadVersion.
	Version int `json:"version"`
	// TaskID identifies the task the run was started for.
	TaskID string `json:"task_id"`
	// TaskRunID identifies the run. There is at most one callback per run,
	// so receivers can use it to discard a repeated delivery.
	TaskRunID string `json:"task_run_id"`
	// Status is the run's final status.
	Status Status `json:"status"`
	// Reason is why the run failed, when Osmia recorded one.
	Reason string `json:"reason,omitempty"`
	// Summary is the agent's own one-line summary of the run, when it gave
	// one.
	Summary string `json:"summary,omitempty"`
	// Findings is the agent's structured output, passed through unchanged,
	// or null when there is none or it could not be sent.
	Findings json.RawMessage `json:"findings"`
	// FindingsError says why Findings is null. Empty when Findings is set.
	FindingsError string `json:"findings_error,omitempty"`
	// WorkspaceScan is what the scan of a read_only run's workspace found
	// before its agent started. Only read_only runs carry it.
	WorkspaceScan *WorkspaceScan `json:"workspace_scan,omitempty"`
	// Usage is the cost and token usage the agent reported.
	Usage Usage `json:"usage"`
	// EndedAt is when the run reached its final status.
	EndedAt time.Time `json:"ended_at"`
}

// WorkspaceScan is the report of the workspace scan, with the two verdicts
// a receiver acts on worked out from it.
type WorkspaceScan struct {
	// Complete is false when a file was withheld from the agent, or the
	// scan's report could not be read: the review did not see everything.
	Complete bool `json:"complete"`
	// ApprovalBlocked is true when the review is incomplete or text aimed
	// at the reviewer was found, so an AI must not approve the change.
	ApprovalBlocked bool `json:"approval_blocked"`
	workspacescan.Report
}

// Usage is the cost and token usage of a run's latest attempt, as reported
// by the agent. Zero when the agent reported none.
type Usage struct {
	CostUSD      float64 `json:"cost_usd"`
	InputTokens  int     `json:"input_tokens"`
	OutputTokens int     `json:"output_tokens"`
}

// Reasons Findings can be null.
const (
	findingsMissing = "the agent produced no structured output"
	findingsInvalid = "the agent's structured output is not valid JSON"
)

// newPayload builds the callback body for a run that has ended with status.
// result is the agent's result, which may be nil, and reason why the run
// failed, which is empty for a run that succeeded.
func newPayload(tr *taskrun.TaskRun, status Status, result *engine.TaskResult, reason string, maxFindingsBytes int) Payload {
	findings, findingsErr := findingsOf(result, maxFindingsBytes)
	return Payload{
		Version:       PayloadVersion,
		TaskID:        tr.TicketID,
		TaskRunID:     tr.ID,
		Status:        status,
		Reason:        reason,
		Summary:       summaryOf(result),
		Findings:      findings,
		FindingsError: findingsErr,
		WorkspaceScan: workspaceScanOf(tr),
		Usage:         usageOf(result),
		EndedAt:       tr.UpdatedAt.UTC(),
	}
}

// findingsOf returns the agent's structured output when it is present, valid
// JSON and no larger than maxBytes, or nil and the reason it is not sent.
// Osmia does not know the shape of the output, which is whatever the run's
// JSON schema asked for, so it checks nothing beyond that.
func findingsOf(result *engine.TaskResult, maxBytes int) (json.RawMessage, string) {
	if result == nil {
		return nil, findingsMissing
	}
	raw := bytes.TrimSpace(result.RawStructured)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, findingsMissing
	}
	if len(raw) > maxBytes {
		return nil, fmt.Sprintf("the agent's structured output is %d bytes, more than the limit of %d", len(raw), maxBytes)
	}
	if !json.Valid(raw) {
		return nil, findingsInvalid
	}
	return json.RawMessage(raw), ""
}

// workspaceScanOf returns the workspace scan of a read_only run, or nil for
// any other run. A read_only run without a recorded report, whose Job never
// reported one, is sent as incomplete rather than without one, so a
// receiver never takes a missing scan for a clean one.
func workspaceScanOf(tr *taskrun.TaskRun) *WorkspaceScan {
	if tr.ExecutionMode != engine.ModeReadOnly {
		return nil
	}
	report := tr.WorkspaceScan
	if report == nil {
		report = workspacescan.Unavailable("the run ended before the scan reported")
	}
	return &WorkspaceScan{
		Complete:        report.Complete(),
		ApprovalBlocked: report.ApprovalBlocked(),
		Report:          *report,
	}
}

func summaryOf(result *engine.TaskResult) string {
	if result == nil {
		return ""
	}
	return result.Summary
}

// usageOf reports the cost and token counts on the latest attempt's result.
// They are read from the result rather than from TaskRun.CostUSD, which is
// not reset between attempts, so a retry that reports no cost is never sent
// an earlier attempt's.
func usageOf(result *engine.TaskResult) Usage {
	if result == nil {
		return Usage{}
	}
	usage := Usage{CostUSD: result.CostEstimateUSD}
	if result.TokenUsage != nil {
		usage.InputTokens = result.TokenUsage.InputTokens
		usage.OutputTokens = result.TokenUsage.OutputTokens
	}
	return usage
}
