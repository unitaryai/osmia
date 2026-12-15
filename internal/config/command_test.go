package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/pkg/engine"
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
		{"shadow command on another engine", "  codex:\n    shadow_command: [tool]\n", "shadow_command"},
		{"negative max retries", validCommand + "    max_retries: -1\n", "engines.command: max_retries must not be negative"},
		{"empty shadow argv", validCommand + "    shadow_command: []\n", "shadow_command"},
		{"literal shadow flag override", validCommand + "    env: {OSMIA_SHADOW: override}\n", "env.OSMIA_SHADOW"},
		{"secret shadow flag override", validCommand + "    secret_key_refs: {OSMIA_SHADOW: {secret_name: tool-auth, key: token}}\n", "secret_key_refs.OSMIA_SHADOW"},
		{"shadow secret flag override", validCommand + "    shadow_secret_key_refs: {OSMIA_SHADOW: {secret_name: tool-auth, key: token}}\n", "shadow_secret_key_refs.OSMIA_SHADOW"},
		{"missing shadow repository mapping", validCommand + "    shadow_secret_key_refs: {GITLAB_TOKEN: {per_repository: true, key: token}}\n", "shadow_secret_key_refs.GITLAB_TOKEN requires non-empty repository_secrets"},
		{"literal follow-up flag override", validCommand + "    env: {OSMIA_FOLLOW_UP: override}\n", "env.OSMIA_FOLLOW_UP"},
		{"secret follow-up head override", validCommand + "    secret_key_refs: {OSMIA_HEAD_SHA: {secret_name: tool-auth, key: token}}\n", "secret_key_refs.OSMIA_HEAD_SHA"},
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
		{"negative deadline", commandEngine + enabled + release + "  active_deadline_seconds: -1\n", "merge_release.active_deadline_seconds"},
		{"negative deadline when disabled", "merge_release:\n  active_deadline_seconds: -1\n", "merge_release.active_deadline_seconds"},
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

func TestLoadServiceAccountTokenRequirements(t *testing.T) {
	const commandConfig = "engines:\n  command:\n    image: tool:v1\n    command: [tool]\n    service_account_token: true\n"
	const account = "  service_account_name: osmia-agent\n"
	for _, tt := range []struct{ name, execution, wantError string }{
		{"job with a named account", "  backend: job\n" + account, ""},
		{"job without a named account", "  backend: job\n", "service_account_token requires execution.service_account_name"},
		{"sandbox", "  backend: sandbox\n" + account, "service_account_token requires execution.backend: job"},
		{"local", "  backend: local\n" + account, "service_account_token requires execution.backend: job"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "osmia.yaml")
			require.NoError(t, os.WriteFile(path, []byte("execution:\n"+tt.execution+commandConfig), 0o600))
			_, err := Load(path)
			if tt.wantError == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantError)
		})
	}
}

func TestLoadRejectsInvalidRepositorySecrets(t *testing.T) {
	const commandConfig = "  command:\n    image: tool:v1\n    command: [tool]\n"
	const repositorySecrets = "    repository_secrets: {'https://gitlab.example.com/group/repo': repo-auth}\n"
	const repositoryRef = "    secret_key_refs: {TOKEN: {per_repository: true, key: token}}\n"
	const sidecar = "    sidecars:\n      - name: session\n        run_as_user: 10001\n"

	for _, tt := range []struct{ name, yaml string }{
		{"missing map", commandConfig + repositoryRef},
		{"conflicting ref", commandConfig + repositorySecrets + "    secret_key_refs: {TOKEN: {per_repository: true, secret_name: tool-auth, key: token}}\n"},
		{"missing sidecar plain ref name", commandConfig + sidecar + "        secret_key_refs: {TOKEN: {key: token}}\n"},
		{"invalid secret name", commandConfig + "    repository_secrets: {'https://gitlab.example.com/group/repo': Invalid_Name}\n"},
		{"key with userinfo", commandConfig + "    repository_secrets: {'https://user@gitlab.example.com/group/repo': repo-auth}\n"},
		{"normalised duplicate", commandConfig + "    repository_secrets: {'https://gitlab.example.com/group/repo': repo-auth, 'https://GITLAB.EXAMPLE.COM/group/repo.git/': other-auth}\n"},
		{"other engine ref", "  codex:\n" + repositoryRef},
		{"other engine sidecar ref", "  claude-code:\n" + sidecar + "        secret_key_refs: {TOKEN: {per_repository: true, key: token}}\n"},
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
		name, judge         string
		review, competitive bool
		wantError           bool
	}{
		{name: "review with command engine only", review: true},
		{name: "command judge", judge: "command", competitive: true, wantError: true},
		{name: "judge without a decision stream", judge: "aider", competitive: true, wantError: true},
		{name: "judge with a decision stream", judge: "claude-code", competitive: true},
		{name: "unconfigured judge", judge: "codex", competitive: true, wantError: true},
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
			err := cfg.Validate()
			if tt.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestMergeReleaseRequiresJobDeadline(t *testing.T) {
	for _, tt := range []struct {
		name                                             string
		commandSeconds, releaseSeconds, guardRailMinutes int
	}{
		{name: "no deadline"},
		{name: "command deadline", commandSeconds: 60},
		{name: "guard rail deadline", guardRailMinutes: 1},
		{name: "release deadline", releaseSeconds: 60},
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
					ActiveDeadlineSeconds: tt.releaseSeconds,
				},
			}
			err := cfg.Validate()
			if tt.commandSeconds == 0 && tt.releaseSeconds == 0 && tt.guardRailMinutes == 0 {
				require.ErrorContains(t, err, "merge_release requires a positive job deadline")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestLoadCommandReviewResponseWithShadowAndSidecars(t *testing.T) {
	const yaml = `shadow: true
taskrun_store:
  backend: sqlite
review_response:
  enabled: true
engines:
  default: command
  command:
    image: tool:v1
    command: [tool, apply]
    shadow_command: [tool, check]
    shadow_secret_key_refs: {GITLAB_TOKEN: {secret_name: tool-reader, key: token}}
    repository_secrets: {"https://gitlab.example.com/group/repo": repo-reader}
    sidecars:
      - name: session
        run_as_user: 10001
        shadow_secret_key_refs: {GITHUB_TOKEN: {per_repository: true, key: token}}
`
	path := filepath.Join(t.TempDir(), "osmia.yaml")
	require.NoError(t, os.WriteFile(path, []byte(yaml), 0o600))
	cfg, err := Load(path)
	require.NoError(t, err)
	require.True(t, cfg.Shadow)
	require.True(t, cfg.ReviewResponse.Enabled)
	require.Equal(t, []string{"tool", "check"}, cfg.Engines.Command.ShadowCommand)
	require.Equal(t, engine.SecretKeyRef{SecretName: "tool-reader", Key: "token"}, cfg.Engines.Command.ShadowSecretKeyRefs["GITLAB_TOKEN"])
	require.Len(t, cfg.Engines.Command.Sidecars, 1)
	require.Equal(t, "session", cfg.Engines.Command.Sidecars[0].Name)
	require.Equal(t, engine.SecretKeyRef{PerRepository: true, Key: "token"}, cfg.Engines.Command.Sidecars[0].ShadowSecretKeyRefs["GITHUB_TOKEN"])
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
			require.Error(t, err)
		})
	}
}
