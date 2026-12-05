package command

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/pkg/engine"
)

func TestBuildExecutionSpecRefusesShadow(t *testing.T) {
	eng := New(Config{Image: "tool:1", Command: []string{"tool"}})

	_, err := eng.BuildExecutionSpec(engine.Task{Shadow: true}, engine.EngineConfig{})

	require.ErrorContains(t, err, "shadow mode")
}

func TestBuildExecutionSpec(t *testing.T) {
	cfg := Config{
		Image:                 "registry.example.com/tool:v1",
		Command:               []string{"/usr/local/bin/tool", "--label", "two words"},
		Env:                   map[string]string{"TOOL_MODE": "check"},
		SecretKeyRefs:         map[string]engine.SecretKeyRef{"TOOL_TOKEN": {SecretName: "tool-auth", Key: "token"}},
		ResourceRequests:      engine.Resources{CPU: "100m", Memory: "64Mi"},
		ResourceLimits:        engine.Resources{CPU: "1", Memory: "256Mi"},
		ActiveDeadlineSeconds: 120,
	}
	eng := New(cfg)
	task := engine.Task{ID: "task-1", TicketID: "TICKET-1", RepoURL: "https://git.example.com/team/repo"}
	spec, err := eng.BuildExecutionSpec(task, engine.EngineConfig{
		TimeoutSeconds: 600,
		APIKeySecret:   "model-auth",
		SecretKeyRefs:  map[string]engine.SecretKeyRef{"GITLAB_TOKEN": {SecretName: "scm-auth", Key: "token"}},
	})
	require.NoError(t, err)

	assert.Equal(t, &engine.ExecutionSpec{
		Image:   "registry.example.com/tool:v1",
		Command: []string{"/usr/local/bin/tool", "--label", "two words"},
		Env: map[string]string{
			"OSMIA_TASK_ID":   "task-1",
			"OSMIA_TICKET_ID": "TICKET-1",
			"OSMIA_REPO_URL":  "https://git.example.com/team/repo",
			"TOOL_MODE":       "check",
		},
		SecretKeyRefs:         cfg.SecretKeyRefs,
		ResourceRequests:      cfg.ResourceRequests,
		ResourceLimits:        cfg.ResourceLimits,
		ActiveDeadlineSeconds: 120,
	}, spec)
}

func TestBuildExecutionSpecCapsDeadline(t *testing.T) {
	eng := New(Config{Image: "tool:v1", Command: []string{"tool"}, ActiveDeadlineSeconds: 120})
	spec, err := eng.BuildExecutionSpec(engine.Task{}, engine.EngineConfig{TimeoutSeconds: 60})
	require.NoError(t, err)
	assert.Equal(t, 60, spec.ActiveDeadlineSeconds)
}
