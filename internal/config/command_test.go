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
		{"sandbox sidecars", "sandbox", validSidecar},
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

func TestLoadRepositorySecrets(t *testing.T) {
	const commandConfig = "  command:\n    image: tool:v1\n    command: [tool]\n"
	const repositorySecrets = "    repository_secrets: {'https://gitlab.example.com/group/repo': repo-auth}\n"
	const repositoryRef = "    secret_key_refs: {TOKEN: {per_repository: true, key: token}}\n"
	const sidecar = "    sidecars:\n      - name: session\n        run_as_user: 10001\n"

	for _, tt := range []struct{ name, yaml, wantError string }{
		{"valid main ref", commandConfig + repositorySecrets + repositoryRef, ""},
		{"valid sidecar ref", commandConfig + repositorySecrets + sidecar + "        secret_key_refs: {TOKEN: {per_repository: true, key: token}}\n", ""},
		{"plain ref without map", commandConfig + "    secret_key_refs: {TOKEN: {secret_name: tool-auth, key: token}}\n", ""},
		{"missing map", commandConfig + repositoryRef, "repository_secrets"},
		{"empty map for sidecar", commandConfig + "    repository_secrets: {}\n" + sidecar + "        secret_key_refs: {TOKEN: {per_repository: true, key: token}}\n", "repository_secrets"},
		{"conflicting ref", commandConfig + repositorySecrets + "    secret_key_refs: {TOKEN: {per_repository: true, secret_name: tool-auth, key: token}}\n", "secret_name"},
		{"missing plain ref name", commandConfig + "    secret_key_refs: {TOKEN: {key: token}}\n", "secret_name"},
		{"missing sidecar plain ref name", commandConfig + sidecar + "        secret_key_refs: {TOKEN: {key: token}}\n", "secret_name"},
		{"empty secret name", commandConfig + "    repository_secrets: {'https://gitlab.example.com/group/repo': ''}\n", "repository_secrets"},
		{"invalid secret name", commandConfig + "    repository_secrets: {'https://gitlab.example.com/group/repo': Invalid_Name}\n", "repository_secrets"},
		{"scheme-less key", commandConfig + "    repository_secrets: {gitlab.example.com/group/repo: repo-auth}\n", "repository_secrets"},
		{"HTTP key", commandConfig + "    repository_secrets: {'http://gitlab.example.com/group/repo': repo-auth}\n", "repository_secrets"},
		{"key with userinfo", commandConfig + "    repository_secrets: {'https://user@gitlab.example.com/group/repo': repo-auth}\n", "repository_secrets"},
		{"key without path", commandConfig + "    repository_secrets: {'https://gitlab.example.com': repo-auth}\n", "repository_secrets"},
		{"normalised duplicate", commandConfig + "    repository_secrets: {'https://gitlab.example.com/group/repo': repo-auth, 'https://GITLAB.EXAMPLE.COM/group/repo.git/': other-auth}\n", "duplicate repository URLs"},
		{"other engine ref", "  codex:\n" + repositoryRef, "per_repository"},
		{"other engine sidecar ref", "  claude-code:\n" + sidecar + "        secret_key_refs: {TOKEN: {per_repository: true, key: token}}\n", "per_repository"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "osmia.yaml")
			require.NoError(t, os.WriteFile(path, []byte("engines:\n"+tt.yaml), 0o600))
			_, err := Load(path)
			if tt.wantError == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantError)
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

func TestLoadRejectsCompetitiveExecutionWithRepositorySecretRefs(t *testing.T) {
	const base = `competitive_execution:
  enabled: true
engines:
  command:
    image: tool:v1
    command: [tool]
    repository_secrets:
      https://gitlab.example.com/group/repo: repo-auth
`
	for _, tt := range []struct {
		name, refs string
	}{
		{"main container", "    secret_key_refs: {TOKEN: {per_repository: true, key: token}}\n"},
		{"sidecar", "    sidecars:\n      - name: session\n        run_as_user: 10001\n        secret_key_refs: {TOKEN: {per_repository: true, key: token}}\n"},
		{"fixed reference", "    secret_key_refs: {TOKEN: {secret_name: tool-auth, key: token}}\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "osmia.yaml")
			require.NoError(t, os.WriteFile(path, []byte(base+tt.refs), 0o600))
			_, err := Load(path)
			if tt.name == "fixed reference" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "competitive_execution")
		})
	}
}
