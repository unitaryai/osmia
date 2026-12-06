package command_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/sandboxbuilder"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
)

func TestJobServiceAccount(t *testing.T) {
	const commandConfig = "engines:\n  command:\n    image: tool:v1\n    command: [tool]\n"
	for _, tt := range []struct {
		name, account string
		invalid       bool
	}{
		{name: "named", account: "tool-agent.workload"},
		{name: "unset"},
		{name: "invalid", account: "Tool_Agent", invalid: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			yaml := commandConfig
			if tt.account != "" {
				yaml += "    service_account_name: " + tt.account + "\n"
			}
			path := filepath.Join(t.TempDir(), "osmia.yaml")
			require.NoError(t, os.WriteFile(path, []byte(yaml), 0o600))
			cfg, err := config.Load(path)
			if tt.invalid {
				require.ErrorContains(t, err, "engines.command: service_account_name")
				return
			}
			require.NoError(t, err)

			spec, err := command.New(*cfg.Engines.Command).BuildExecutionSpec(engine.Task{}, engine.EngineConfig{})
			require.NoError(t, err)
			job, err := jobbuilder.NewJobBuilder("agents").Build("tr-1", command.Name, spec)
			require.NoError(t, err)
			assert.Equal(t, tt.account, job.Spec.Template.Spec.ServiceAccountName)
			assert.Nil(t, job.Spec.Template.Spec.AutomountServiceAccountToken)

			sandboxJob, err := sandboxbuilder.New("agents", cfg.Execution.Sandbox).Build("tr-1", command.Name, spec)
			require.NoError(t, err)
			assert.Equal(t, tt.account, sandboxJob.Spec.Template.Spec.ServiceAccountName)
			assert.Nil(t, sandboxJob.Spec.Template.Spec.AutomountServiceAccountToken)
		})
	}
}

func TestBuildExecutionSpecUsesOnlyCommandCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "osmia.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`engines:
  command:
    image: tool:v1
    command: [tool]
    active_deadline_seconds: 120
    secret_env: {TOOL_CONFIG: whole-secret}
    secret_key_refs:
      TOOL_TOKEN: {secret_name: tool-auth, key: token}
`), 0o600))
	cfg, err := config.Load(path)
	require.NoError(t, err)
	spec, err := command.New(*cfg.Engines.Command).BuildExecutionSpec(engine.Task{}, engine.EngineConfig{
		TimeoutSeconds: 60,
		APIKeySecret:   "model-auth",
		SecretKeyRefs:  map[string]engine.SecretKeyRef{"GITLAB_TOKEN": {SecretName: "scm-auth", Key: "token"}},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]engine.SecretKeyRef{"TOOL_TOKEN": {SecretName: "tool-auth", Key: "token"}}, spec.SecretKeyRefs)
	assert.Empty(t, spec.SecretEnv)
	assert.Equal(t, 60, spec.ActiveDeadlineSeconds)
}
