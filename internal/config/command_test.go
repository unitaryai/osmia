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

func TestLoadRejectsInvalidShadowCommand(t *testing.T) {
	const validCommand = "  command:\n    image: tool:v1\n    command: [tool]\n"
	for _, tt := range []struct{ name, yaml string }{
		{"shadow command on another engine", "  codex:\n    shadow_command: [tool]\n"},
		{"empty shadow argv", validCommand + "    shadow_command: []\n"},
		{"literal shadow flag override", validCommand + "    env: {OSMIA_SHADOW: override}\n"},
		{"secret shadow flag override", validCommand + "    secret_key_refs: {OSMIA_SHADOW: {secret_name: tool-auth, key: token}}\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "osmia.yaml")
			require.NoError(t, os.WriteFile(path, []byte("engines:\n"+tt.yaml), 0o600))
			_, err := Load(path)
			require.Error(t, err)
		})
	}
}

func TestValidatePromptEngineRoles(t *testing.T) {
	for _, tt := range []struct {
		name, fallback, judge string
		review, competitive   bool
		wantErrorField        string
	}{
		{name: "review without eligible engine", fallback: "codex", review: true, wantErrorField: "review_response"},
		{name: "review with eligible fallback", fallback: "claude-code", review: true},
		{name: "command judge", judge: "command", competitive: true, wantErrorField: "competitive_execution.judge_engine"},
		{name: "judge without a decision stream", judge: "aider", competitive: true, wantErrorField: "competitive_execution.judge_engine"},
		{name: "judge with a decision stream", judge: "claude-code", competitive: true},
		{name: "unconfigured judge", judge: "codex", competitive: true, wantErrorField: "competitive_execution.judge_engine"},
		{name: "disabled tournaments ignore retained judge", judge: "aider"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{
				Engines: EnginesConfig{
					Default: command.Name,
					Command: &command.Config{Image: "tool:v1", Command: []string{"tool"}},
					Aider:   &AiderEngineConfig{},
				},
				ReviewResponse:       ReviewResponseConfig{Enabled: tt.review},
				CompetitiveExecution: CompetitiveExecutionConfig{Enabled: tt.competitive, JudgeEngine: tt.judge},
			}
			if tt.fallback != "" {
				cfg.Engines.FallbackEngines = []string{tt.fallback}
			}
			err := cfg.Validate()
			if tt.wantErrorField != "" {
				require.ErrorContains(t, err, tt.wantErrorField)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
