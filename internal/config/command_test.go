package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/pkg/engine/command"
)

func TestLoadRejectsInvalidCommandEngine(t *testing.T) {
	const validCommand = "  command:\n    image: tool:v1\n    command: [tool]\n"
	for _, tt := range []struct{ name, yaml string }{
		{"missing block", "  default: command\n"},
		{"invalid image", "  command:\n    image: https://example.com/tool\n    command: [tool]\n"},
		{"missing executable", "  command:\n    image: tool:v1\n"},
		{"literal task identity override", validCommand + "    env: {OSMIA_TASK_ID: override}\n"},
		{"secret task identity override", validCommand + "    secret_key_refs: {OSMIA_TASK_ID: {secret_name: tool-auth, key: token}}\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "osmia.yaml")
			require.NoError(t, os.WriteFile(path, []byte("engines:\n"+tt.yaml), 0o600))
			_, err := Load(path)
			require.Error(t, err)
		})
	}
}

func TestLoadCommandEngineShadowCommand(t *testing.T) {
	const validCommand = "  command:\n    image: tool:v1\n    command: [tool]\n"
	for _, tt := range []struct{ name, yaml, wantError string }{
		{"valid shadow argv", validCommand + "    shadow_command: [tool, preview]\n", ""},
		{"shadow command on another engine", "  codex:\n    shadow_command: [tool]\n", "shadow_command is only supported under engines.command"},
		{"empty shadow argv", validCommand + "    shadow_command: []\n", "shadow_command must contain an executable"},
		{"blank shadow executable", validCommand + "    shadow_command: [' ', arg]\n", "shadow_command must contain an executable"},
		{"null byte in shadow argument", validCommand + "    shadow_command: [tool, \"\\0\"]\n", "shadow_command argument 1 contains a null byte"},
		{"literal shadow flag override", validCommand + "    env: {OSMIA_SHADOW: override}\n", "OSMIA_SHADOW"},
		{"secret shadow flag override", validCommand + "    secret_key_refs: {OSMIA_SHADOW: {secret_name: tool-auth, key: token}}\n", "OSMIA_SHADOW"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "osmia.yaml")
			require.NoError(t, os.WriteFile(path, []byte("engines:\n"+tt.yaml), 0o600))
			cfg, err := Load(path)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{"tool", "preview"}, cfg.Engines.Command.ShadowCommand)
		})
	}
}

func TestValidatePromptEngineRoles(t *testing.T) {
	for _, tt := range []struct {
		name, fallback, judge          string
		review, competitive, wantError bool
	}{
		{name: "review without eligible engine", fallback: "codex", review: true, wantError: true},
		{name: "review with eligible fallback", fallback: "claude-code", review: true},
		{name: "command judge", judge: "command", competitive: true, wantError: true},
		{name: "unconfigured judge", judge: "codex", competitive: true, wantError: true},
		{name: "disabled tournaments ignore retained judge", judge: "codex"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{
				Engines:              EnginesConfig{Default: command.Name, Command: &command.Config{Image: "tool:v1", Command: []string{"tool"}}},
				ReviewResponse:       ReviewResponseConfig{Enabled: tt.review},
				CompetitiveExecution: CompetitiveExecutionConfig{Enabled: tt.competitive, JudgeEngine: tt.judge},
			}
			if tt.fallback != "" {
				cfg.Engines.FallbackEngines = []string{tt.fallback}
			}
			err := cfg.Validate()
			if tt.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
