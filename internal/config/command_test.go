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
		{name: "unknown sidecar volume", yaml: `  command:
    image: tool:v1
    command: [tool]
    sidecars:
      - name: session
        run_as_user: 10001
        volume_mounts: [{name: missing, mount_path: /run/session}]
`, errMsg: `unknown volume "missing"`},
		{name: "root sidecar", yaml: `  command:
    image: tool:v1
    command: [tool]
    sidecars:
      - name: session
        run_as_user: 0
`, errMsg: "run_as_user must be positive"},
		{name: "duplicate sidecar name", yaml: `  command:
    image: tool:v1
    command: [tool]
    sidecars:
      - {name: session, run_as_user: 10001}
      - {name: session, run_as_user: 10002}
`, errMsg: `duplicate or reserved sidecar name "session"`},
		{name: "sidecar whole secret", yaml: `  command:
    image: tool:v1
    command: [tool]
    sidecars:
      - name: session
        run_as_user: 10001
        secret_env: {SESSION_CONFIG: session-config}
`, errMsg: "sidecars require secret_key_refs instead of secret_env"},
		{name: "PVC volume", yaml: `  command:
    image: tool:v1
    command: [tool]
    volumes:
      - {name: data, mount_path: /data, pvc_name: data-claim}
`, errMsg: "pvc_name"},
		{name: "volume subpath", yaml: `  command:
    image: tool:v1
    command: [tool]
    volumes:
      - {name: data, mount_path: /data, sub_path: folder}
`, errMsg: "sub_path"},
		{name: "valid", yaml: `  default: command
  command:
    image: registry.example.com/tool:v1
    command: [tool, check, '$(OSMIA_TICKET_ID)', '$$(OSMIA_TICKET_ID)']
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
    volumes:
      - name: socket
        mount_path: /run/session
      - name: settings
        configmap_name: tool-settings
    sidecars:
      - name: session
        run_as_user: 10001
        run_as_group: 10001
        secret_key_refs:
          SESSION_TOKEN: {secret_name: session-auth, key: token}
        volume_mounts:
          - name: socket
            mount_path: /run/driver
        resource_limits:
          cpu: 250m
    active_deadline_seconds: 120
`},
	}
	for _, name := range []string{"OSMIA_TASK_ID", "OSMIA_TICKET_ID", "OSMIA_REPO_URL"} {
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
			require.Equal(t, "tool-auth", cfg.Engines.Command.SecretKeyRefs["TOOL_TOKEN"].SecretName)
			require.Equal(t, "64Mi", cfg.Engines.Command.ResourceRequests.Memory)
			require.Equal(t, 120, cfg.Engines.Command.ActiveDeadlineSeconds)

			require.Equal(t, []engine.VolumeMount{
				{Name: "socket", MountPath: "/run/session"},
				{Name: "settings", ConfigMapName: "tool-settings"},
			}, spec.Volumes)
			require.Len(t, spec.Sidecars, 1)
			sidecar := spec.Sidecars[0]
			require.Equal(t, int64(10001), sidecar.RunAsUser)
			require.NotNil(t, sidecar.RunAsGroup)
			require.Equal(t, int64(10001), *sidecar.RunAsGroup)
			require.Equal(t, []engine.SidecarMount{{Name: "socket", MountPath: "/run/driver"}}, sidecar.VolumeMounts)
			require.Equal(t, engine.SecretKeyRef{SecretName: "session-auth", Key: "token"}, sidecar.SecretKeyRefs["SESSION_TOKEN"])
			require.Equal(t, "250m", sidecar.ResourceLimits.CPU)
		})
	}
}

func TestLoadCommandExecutionBackend(t *testing.T) {
	const base = `engines:
  command:
    image: tool:v1
    command: [tool]
`
	const sidecars = `    sidecars:
      - {name: session, run_as_user: 10001}
`
	tests := []struct {
		name    string
		backend string
		extra   string
		wantErr string
	}{
		{name: "local sidecars", backend: "local", extra: sidecars, wantErr: "sidecars require execution.backend: job"},
		{name: "sandbox sidecars", backend: "sandbox", extra: sidecars, wantErr: "sidecars require execution.backend: job"},
		{name: "job sidecars", backend: "job", extra: sidecars},
		{name: "local without sidecars", backend: "local"},
		{name: "sandbox without sidecars", backend: "sandbox"},
		{
			name: "sandbox ConfigMap", backend: "sandbox", wantErr: "sandbox requires mounted emptyDir command volumes",
			extra: "    volumes: [{name: config, mount_path: /config, configmap_name: config}]\n",
		},
		{
			name: "sandbox unmounted volume", backend: "sandbox", wantErr: "sandbox requires mounted emptyDir command volumes",
			extra: "    volumes: [{name: data}]\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "osmia.yaml")
			yaml := "execution:\n  backend: " + tt.backend + "\n" + base + tt.extra
			require.NoError(t, os.WriteFile(path, []byte(yaml), 0o600))
			_, err := Load(path)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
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
