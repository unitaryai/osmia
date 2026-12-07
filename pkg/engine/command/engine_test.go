package command_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
)

func TestBuildExecutionSpecRefusesShadow(t *testing.T) {
	eng := command.New(command.Config{Image: "tool:1", Command: []string{"tool"}})

	_, err := eng.BuildExecutionSpec(engine.Task{Shadow: true}, engine.EngineConfig{})

	require.Error(t, err)
}

func TestBuildExecutionSpecUsesOnlyCommandCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "osmia.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`engines:
  command:
    image: tool:v1
    command: [tool]
    secret_env: {TOOL_CONFIG: whole-secret}
    secret_key_refs:
      TOOL_TOKEN: {secret_name: tool-auth, key: token}
`), 0o600))
	cfg, err := config.Load(path)
	require.NoError(t, err)
	spec, err := command.New(*cfg.Engines.Command).BuildExecutionSpec(engine.Task{TaskRunID: "tr-1"}, engine.EngineConfig{
		APIKeySecret:  "model-auth",
		SecretKeyRefs: map[string]engine.SecretKeyRef{"GITLAB_TOKEN": {SecretName: "scm-auth", Key: "token"}},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]engine.SecretKeyRef{"TOOL_TOKEN": {SecretName: "tool-auth", Key: "token"}}, spec.SecretKeyRefs)
	assert.Equal(t, "tr-1", spec.Env["OSMIA_TASK_RUN_ID"])
	assert.Empty(t, spec.SecretEnv)
}
