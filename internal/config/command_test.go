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
	for _, tt := range []struct{ name, yaml, wantError string }{
		{"missing block", "  default: command\n", "engines.command"},
		{"invalid image", "  command:\n    image: https://example.com/tool\n    command: [tool]\n", "image must be a valid container image reference"},
		{"missing executable", "  command:\n    image: tool:v1\n", "command must contain an executable"},
		{"literal task identity override", validCommand + "    env: {OSMIA_TASK_ID: override}\n", "env.OSMIA_TASK_ID"},
		{"literal task run identity override", validCommand + "    env: {OSMIA_TASK_RUN_ID: override}\n", "env.OSMIA_TASK_RUN_ID"},
		{"literal execution mode override", validCommand + "    env: {OSMIA_EXECUTION_MODE: override}\n", "env.OSMIA_EXECUTION_MODE"},
		{"secret task identity override", validCommand + "    secret_key_refs: {OSMIA_TASK_ID: {secret_name: tool-auth, key: token}}\n", "secret_key_refs.OSMIA_TASK_ID"},
		{"secret task run identity override", validCommand + "    secret_key_refs: {OSMIA_TASK_RUN_ID: {secret_name: tool-auth, key: token}}\n", "secret_key_refs.OSMIA_TASK_RUN_ID"},
		{"secret execution mode override", validCommand + "    secret_key_refs: {OSMIA_EXECUTION_MODE: {secret_name: tool-auth, key: token}}\n", "secret_key_refs.OSMIA_EXECUTION_MODE"},
		{"unsupported secret_env", validCommand + "    secret_env: {TOOL_CONFIG: tool-auth}\n", `engines.command: unknown key "secret_env"`},
		{"misspelt key", validCommand + "    active_deadline_second: 120\n", `engines.command: unknown key "active_deadline_second"`},
		{"unknown merged key", validCommand + "    <<: {secret_env: {TOOL_CONFIG: tool-auth}}\n", `engines.command: unknown key "secret_env"`},
		{"missing secret name", validCommand + "    secret_key_refs: {TOOL_TOKEN: {key: token}}\n", "secret_key_refs.TOOL_TOKEN.secret_name is required"},
		{"missing secret key", validCommand + "    secret_key_refs: {TOOL_TOKEN: {secret_name: tool-auth}}\n", "secret_key_refs.TOOL_TOKEN.key is required"},
		{"literal merge URL override", validCommand + "    env: {OSMIA_MERGE_REQUEST_URL: override}\n", "env.OSMIA_MERGE_REQUEST_URL"},
		{"secret merge SHA override", validCommand + "    secret_key_refs: {OSMIA_MERGE_SHA: {secret_name: tool-auth, key: token}}\n", "secret_key_refs.OSMIA_MERGE_SHA"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "osmia.yaml")
			require.NoError(t, os.WriteFile(path, []byte("engines:\n"+tt.yaml), 0o600))
			_, err := Load(path)
			require.ErrorContains(t, err, tt.wantError)
		})
	}
}

func TestLoadMergeRelease(t *testing.T) {
	const commandEngine = "engines:\n  command:\n    image: tool:v1\n    command: [tool]\n    active_deadline_seconds: 600\n"
	const enabled = "merge_release:\n  enabled: true\n"
	const releaseCommand = "  command: [tool, release]\n"
	const authors = "  allowed_authors: [publisher-bot]\n"
	const target = "  target_branch: main\n"
	const release = releaseCommand + authors + target
	for _, tt := range []struct{ name, yaml, wantError string }{
		{"independent of review response", commandEngine + enabled + release, ""},
		{"missing command engine", enabled + releaseCommand, "requires engines.command"},
		{"empty argv", commandEngine + enabled + "  command: []\n", "must contain an executable"},
		{"missing authors", commandEngine + enabled + releaseCommand + target, "merge_release.allowed_authors"},
		{"blank author", commandEngine + enabled + releaseCommand + target + "  allowed_authors: [' ']\n", "merge_release.allowed_authors"},
		{"missing target", commandEngine + enabled + releaseCommand + authors, "merge_release.target_branch"},
		{"with a volatile store", commandEngine + enabled + release + "taskrun_store: {backend: memory}\n", "requires a durable taskrun store"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "osmia.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tt.yaml), 0o600))
			cfg, err := Load(path)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, MergeReleaseConfig{
				Enabled: true, Command: []string{"tool", "release"}, AllowedAuthors: []string{"publisher-bot"}, TargetBranch: "main",
			}, cfg.MergeRelease)
			require.False(t, cfg.ReviewResponse.Enabled)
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

func TestMergeReleaseRequiresJobDeadline(t *testing.T) {
	for _, tt := range []struct {
		name                             string
		commandSeconds, guardRailMinutes int
	}{
		{name: "no deadline"},
		{name: "command deadline", commandSeconds: 60},
		{name: "guard rail deadline", guardRailMinutes: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{
				Engines: EnginesConfig{
					Default: command.Name,
					Command: &command.Config{Image: "tool:v1", Command: []string{"tool"}, ActiveDeadlineSeconds: tt.commandSeconds},
				},
				GuardRails: GuardRailsConfig{MaxJobDurationMinutes: tt.guardRailMinutes},
				MergeRelease: MergeReleaseConfig{
					Enabled: true, Command: []string{"tool", "release"}, AllowedAuthors: []string{"publisher-bot"}, TargetBranch: "main",
				},
			}
			err := cfg.Validate()
			if tt.commandSeconds == 0 && tt.guardRailMinutes == 0 {
				require.ErrorContains(t, err, "merge_release requires a positive job deadline")
			} else {
				require.NoError(t, err)
			}
		})
	}
}
