// Package adapters registers the agentstream.Translator for each engine
// stream format, keeping internal/agentstream itself free of engine-specific
// imports.
package adapters

import (
	"log/slog"

	"github.com/unitaryai/osmia/internal/agentstream"
	"github.com/unitaryai/osmia/pkg/engine"
)

// Format defines how to read the logs and interpret completion.
type Format struct {
	translator  agentstream.Translator
	FinalResult bool
}

// NewReader constructs a reader for this format's log protocol.
func (f *Format) NewReader(logger *slog.Logger, options ...agentstream.ReaderOption) *agentstream.Reader {
	opts := []agentstream.ReaderOption{agentstream.WithTranslator(f.translator)}
	if f.FinalResult {
		opts = append(opts, agentstream.WithFinalResult())
	}
	return agentstream.NewReader(logger, append(opts, options...)...)
}

var formats = map[engine.StreamFormat]*Format{
	engine.StreamFormatOsmia:   {translator: agentstream.NewPassthroughTranslator()},
	engine.StreamFormatCommand: {translator: agentstream.NewCommandTranslator(), FinalResult: true},
}

// For returns the configuration for a supported stream format.
func For(format engine.StreamFormat) (*Format, bool) {
	t, ok := formats[format]
	return t, ok
}

// ForEngine returns the supported log format for an engine, if any.
func ForEngine(eng engine.ExecutionEngine) (*Format, bool) {
	emitter, ok := eng.(engine.StreamEmitter)
	if !ok {
		return nil, false
	}
	return For(emitter.StreamFormat())
}
