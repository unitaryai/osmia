// Package adapters registers the agentstream.Translator for each engine
// stream format, keeping internal/agentstream itself free of engine-specific
// imports.
package adapters

import (
	"github.com/unitaryai/osmia/internal/agentstream"
	"github.com/unitaryai/osmia/pkg/engine"
)

// translators maps each supported engine.StreamFormat to the Translator that
// converts its raw stdout lines into agentstream.StreamEvents.
var translators = map[engine.StreamFormat]agentstream.Translator{
	engine.StreamFormatOsmia:   agentstream.NewPassthroughTranslator(),
	engine.StreamFormatCommand: agentstream.NewCommandTranslator(),
}

// For returns the Translator registered for format, and whether one is
// registered. Callers should treat an unregistered format as "this engine's
// stream cannot be translated", not start a stream reader for it.
func For(format engine.StreamFormat) (agentstream.Translator, bool) {
	t, ok := translators[format]
	return t, ok
}
