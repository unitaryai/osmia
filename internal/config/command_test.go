package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
)

func TestLoadCommandEngine(t *testing.T) {
	tests := []struct {
		name   string
		yaml   string
		errMsg string
	}{
		{name: "missing block", yaml: "  default: command\n", errMsg: "engines.command is required"},
		{name: "missing image", yaml: "  command:\n    command: [tool]\n", errMsg: "engines.command: image"},
		{name: "invalid image", yaml: "  command:\n    image: https://example.com/tool\n    command: [tool]\n", errMsg: "engines.command: image"},
		{name: "missing command", yaml: "  command:\n    image: tool:v1\n", errMsg: "engines.command: command"},
		{name: "blank executable", yaml: "  command:\n    image: tool:v1\n    command: [' ', arg]\n", errMsg: "engines.command: command"},
		{name: "string command", yaml: "  command:\n    image: tool:v1\n    command: tool\n", errMsg: "parsing config file"},
		{name: "shadow command on another engine", yaml: "  codex:\n    shadow_command: [tool]\n", errMsg: "shadow_command is only supported under engines.command"},
		{name: "empty shadow argv", yaml: "  command:\n    image: tool:v1\n    command: [tool]\n    shadow_command: []\n", errMsg: "engines.command: shadow_command must contain an executable"},
		{name: "blank shadow executable", yaml: "  command:\n    image: tool:v1\n    command: [tool]\n    shadow_command: [' ', arg]\n", errMsg: "engines.command: shadow_command must contain an executable"},
		{name: "null byte in shadow argument", yaml: "  command:\n    image: tool:v1\n    command: [tool]\n    shadow_command: [tool, \"\\0\"]\n", errMsg: "engines.command: shadow_command argument 1 contains a null byte"},
		{name: "valid", yaml: `  default: command
  command:
    image: registry.example.com/tool:v1
    command: [tool, check, '$(OSMIA_TICKET_ID)', '$$(OSMIA_TICKET_ID)']
    shadow_command: [tool, preview]
    env:
      TOOL_MODE: check
    secret_env:
      TOOL_CONFIG: tool-config
    secret_key_refs:
      TOOL_TOKEN:
        secret_name: tool-auth
        key: token
    resource_requests:
      cpu: 100m
      memory: 64Mi
    active_deadline_seconds: 120
`},
	}
	for _, name := range []string{"OSMIA_TASK_ID", "OSMIA_TICKET_ID", "OSMIA_REPO_URL", "OSMIA_SHADOW"} {
		base := "  command:\n    image: tool:v1\n    command: [tool]\n"
		tests = append(tests,
			struct{ name, yaml, errMsg string }{name + " literal override", base + "    env: {" + name + ": override}\n", name},
			struct{ name, yaml, errMsg string }{name + " secret override", base + "    secret_key_refs: {" + name + ": {secret_name: tool-auth, key: token}}\n", name},
		)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "osmia.yaml")
			require.NoError(t, os.WriteFile(path, []byte("engines:\n"+tt.yaml), 0o600))

			cfg, err := Load(path)
			if tt.errMsg != "" {
				require.ErrorContains(t, err, tt.errMsg)
				return
			}
			require.NoError(t, err)
			spec, err := command.New(*cfg.Engines.Command).BuildExecutionSpec(engine.Task{}, engine.EngineConfig{})
			require.NoError(t, err)
			require.Empty(t, spec.SecretEnv)
			require.Equal(t, []string{"tool", "check", "$(OSMIA_TICKET_ID)", "$$(OSMIA_TICKET_ID)"}, spec.Command)
			require.Equal(t, []string{"tool", "preview"}, cfg.Engines.Command.ShadowCommand)
			require.Equal(t, "tool-auth", cfg.Engines.Command.SecretKeyRefs["TOOL_TOKEN"].SecretName)
			require.Equal(t, "64Mi", cfg.Engines.Command.ResourceRequests.Memory)
			require.Equal(t, 120, cfg.Engines.Command.ActiveDeadlineSeconds)
		})
	}
}

func TestValidatePromptEngineRoles(t *testing.T) {
	for _, tt := range []struct {
		name, defaultEngine, fallback, judge, wantError string
		review, competitive                             bool
	}{
		{name: "review without eligible engine", defaultEngine: "command", fallback: "codex", review: true, wantError: "review_response"},
		{name: "review with eligible fallback", defaultEngine: "command", fallback: "claude-code", review: true},
		{name: "command judge", judge: "command", competitive: true, wantError: "competitive_execution.judge_engine"},
		{name: "unconfigured judge", judge: "codex", competitive: true, wantError: "competitive_execution.judge_engine"},
		{name: "disabled tournaments ignore retained judge", judge: "codex"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{
				Engines:              EnginesConfig{Default: tt.defaultEngine, Command: &command.Config{Image: "tool:v1", Command: []string{"tool"}}},
				ReviewResponse:       ReviewResponseConfig{Enabled: tt.review},
				CompetitiveExecution: CompetitiveExecutionConfig{Enabled: tt.competitive, JudgeEngine: tt.judge},
			}
			if tt.fallback != "" {
				cfg.Engines.FallbackEngines = []string{tt.fallback}
			}
			err := cfg.Validate()
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
