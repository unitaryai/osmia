package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/aider"
	"github.com/unitaryai/osmia/pkg/engine/claudecode"
	"github.com/unitaryai/osmia/pkg/engine/cline"
	"github.com/unitaryai/osmia/pkg/engine/codex"
	"github.com/unitaryai/osmia/pkg/engine/opencode"
)

// TestEngineResourcesReachTheExecutionSpec pins that the requests and limits
// configured for an engine are the ones its agent runs with.
func TestEngineResourcesReachTheExecutionSpec(t *testing.T) {
	requests := engine.Resources{CPU: "500m", Memory: "1Gi"}
	limits := engine.Resources{CPU: "2", Memory: "4Gi"}
	cfg := &config.Config{Engines: config.EnginesConfig{
		ClaudeCode: &config.ClaudeCodeEngineConfig{ResourceRequests: requests, ResourceLimits: limits},
		Codex:      &config.CodexEngineConfig{ResourceRequests: requests, ResourceLimits: limits},
		Aider:      &config.AiderEngineConfig{ResourceRequests: requests, ResourceLimits: limits},
		OpenCode:   &config.OpenCodeEngineConfig{ResourceRequests: requests, ResourceLimits: limits},
		Cline:      &config.ClineEngineConfig{ResourceRequests: requests, ResourceLimits: limits},
	}}

	for _, eng := range []engine.ExecutionEngine{claudecode.New(), codex.New(), aider.New(), opencode.New(), cline.New()} {
		t.Run(eng.Name(), func(t *testing.T) {
			r := NewReconciler(cfg, testLogger(), WithEngine(eng))

			spec, err := eng.BuildExecutionSpec(
				engine.Task{ID: "1", Title: "t", RepoURL: "https://github.com/org/repo"},
				r.baseEngineConfig(context.Background(), eng.Name()),
			)
			require.NoError(t, err)
			assert.Equal(t, requests, spec.ResourceRequests)
			assert.Equal(t, limits, spec.ResourceLimits)
		})
	}
}
