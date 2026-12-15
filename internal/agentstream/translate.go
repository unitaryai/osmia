package agentstream

import (
	"encoding/json"
	"fmt"
)

// Translator converts one raw stdout line from an agent pod into zero or
// more stream events. Implementations exist per engine stream format; the
// passthrough translator handles Osmia's native NDJSON envelope format.
//
// Translator is the seam future engines (e.g. Codex, which emits its own
// JSONL format) plug into: each engine's stdout format gets its own
// Translator implementation, registered against its engine.StreamFormat in
// internal/agentstream/adapters, so the reader and forwarder pipeline stay
// unaware of engine-specific wire formats.
type Translator interface {
	// Translate returns the events carried by one log line. A (nil, nil)
	// return means the line carries no signal and is skipped.
	Translate(line []byte) ([]*StreamEvent, error)
}

type eventTranslator func([]byte) (*StreamEvent, error)

// Translate parses a log line carrying a single event.
func (parse eventTranslator) Translate(line []byte) ([]*StreamEvent, error) {
	ev, err := parse(line)
	if err != nil {
		return nil, err
	}
	return []*StreamEvent{ev}, nil
}

// NewPassthroughTranslator returns the Translator for Osmia's native NDJSON
// envelope format (Claude Code stream-json and the e2e fake agent). It wraps
// ParseEvent without changing its parsing or error semantics.
func NewPassthroughTranslator() Translator {
	return eventTranslator(ParseEvent)
}

// NewCommandTranslator returns a translator requiring explicit command result fields.
func NewCommandTranslator() Translator {
	return eventTranslator(func(line []byte) (*StreamEvent, error) {
		return parseEvent(line, parseCommandResult)
	})
}

func parseCommandResult(line []byte) (*ResultEvent, error) {
	var result struct {
		Success         *bool    `json:"success"`
		Summary         *string  `json:"summary"`
		BranchName      string   `json:"branch_name"`
		MergeRequestURL string   `json:"merge_request_url"`
		TotalCostUSD    *float64 `json:"total_cost_usd"`
		HeadSHA         string   `json:"head_sha"`
	}
	if err := json.Unmarshal(line, &result); err != nil {
		return nil, fmt.Errorf("invalid command result: %w", err)
	}
	if result.Success == nil || result.Summary == nil {
		return nil, fmt.Errorf("command result requires success and summary")
	}
	return &ResultEvent{
		Success:         *result.Success,
		Summary:         *result.Summary,
		BranchName:      result.BranchName,
		MergeRequestURL: result.MergeRequestURL,
		TotalCostUSD:    result.TotalCostUSD,
		HeadSHA:         result.HeadSHA,
	}, nil
}
