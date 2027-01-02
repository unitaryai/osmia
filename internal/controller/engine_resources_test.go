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
	type resources struct{ requests, limits engine.Resources }
	// Different values per engine, so one engine's settings can't pass for another's.
	want := map[string]resources{
		"claude-code": {engine.Resources{CPU: "100m", Memory: "1Gi"}, engine.Resources{CPU: "1", Memory: "10Gi"}},
		"codex":       {engine.Resources{CPU: "200m", Memory: "2Gi"}, engine.Resources{CPU: "2", Memory: "20Gi"}},
		"aider":       {engine.Resources{CPU: "300m", Memory: "3Gi"}, engine.Resources{CPU: "3", Memory: "30Gi"}},
		"opencode":    {engine.Resources{CPU: "400m", Memory: "4Gi"}, engine.Resources{CPU: "4", Memory: "40Gi"}},
		"cline":       {engine.Resources{CPU: "500m", Memory: "5Gi"}, engine.Resources{CPU: "5", Memory: "50Gi"}},
	}
	cfg := &config.Config{Engines: config.EnginesConfig{
		ClaudeCode: &config.ClaudeCodeEngineConfig{ResourceRequests: want["claude-code"].requests, ResourceLimits: want["claude-code"].limits},
		Codex:      &config.CodexEngineConfig{ResourceRequests: want["codex"].requests, ResourceLimits: want["codex"].limits},
		Aider:      &config.AiderEngineConfig{ResourceRequests: want["aider"].requests, ResourceLimits: want["aider"].limits},
		OpenCode:   &config.OpenCodeEngineConfig{ResourceRequests: want["opencode"].requests, ResourceLimits: want["opencode"].limits},
		Cline:      &config.ClineEngineConfig{ResourceRequests: want["cline"].requests, ResourceLimits: want["cline"].limits},
	}}

	for _, eng := range []engine.ExecutionEngine{claudecode.New(), codex.New(), aider.New(), opencode.New(), cline.New()} {
		t.Run(eng.Name(), func(t *testing.T) {
			require.Contains(t, want, eng.Name())
			r := NewReconciler(cfg, testLogger(), WithEngine(eng))

			spec, err := eng.BuildExecutionSpec(
				engine.Task{ID: "1", Title: "t", RepoURL: "https://github.com/org/repo"},
				r.baseEngineConfig(context.Background(), eng.Name()),
			)
			require.NoError(t, err)
			assert.Equal(t, want[eng.Name()].requests, spec.ResourceRequests)
			assert.Equal(t, want[eng.Name()].limits, spec.ResourceLimits)
		})
	}
}
