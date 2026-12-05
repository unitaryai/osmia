package agentstream

import (
	"encoding/json"
	"fmt"
)

// Translator converts one raw stdout line into zero or more stream events.
type Translator interface {
	// Translate returns nil with no error for a line carrying no events.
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

// NewPassthroughTranslator returns a translator for Osmia's native NDJSON format.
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
		Success         *bool   `json:"success"`
		Summary         *string `json:"summary"`
		BranchName      string  `json:"branch_name"`
		MergeRequestURL string  `json:"merge_request_url"`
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
	}, nil
}
