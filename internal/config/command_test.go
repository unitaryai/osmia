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
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "osmia.yaml")
			require.NoError(t, os.WriteFile(path, []byte("engines:\n"+tt.yaml), 0o600))
			_, err := Load(path)
			require.ErrorContains(t, err, tt.wantError)
		})
	}
}

func TestLoadRejectsUnsupportedSidecarConfiguration(t *testing.T) {
	const commandConfig = "engines:\n  command:\n    image: tool:v1\n    command: [tool]\n"
	const sidecar = "    sidecars:\n      - name: session\n"
	const validSidecar = sidecar + "        run_as_user: 10001\n"

	for _, tt := range []struct{ name, backend, extra string }{
		{"unknown sidecar volume", "job", validSidecar + "        volume_mounts: [{name: missing, mount_path: /run/session}]\n"},
		{"root sidecar", "job", sidecar + "        run_as_user: 0\n"},
		{"duplicate sidecar name", "job", validSidecar + "      - {name: session, run_as_user: 10002}\n"},
		{"whole Secret import", "job", validSidecar + "        secret_env: {SESSION_CONFIG: session-config}\n"},
		{"PVC volume", "job", "    volumes: [{name: data, mount_path: /data, pvc_name: data-claim}]\n"},
		{"volume subpath", "job", "    volumes: [{name: data, mount_path: /data, sub_path: folder}]\n"},
		{"local sidecars", "local", validSidecar},
		{"sandbox ConfigMap", "sandbox", "    volumes: [{name: config, mount_path: /config, configmap_name: config}]\n"},
		{"sandbox unmounted volume", "sandbox", "    volumes: [{name: data}]\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "osmia.yaml")
			yaml := "execution:\n  backend: " + tt.backend + "\n" + commandConfig + tt.extra
			require.NoError(t, os.WriteFile(path, []byte(yaml), 0o600))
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
