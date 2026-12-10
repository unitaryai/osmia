package command_test

import (
	"os"
	"path/filepath"
	"strings"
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

func TestValidateImageReference(t *testing.T) {
	digest := strings.Repeat("a", 64)
	for _, tt := range []struct {
		name, image string
		valid       bool
	}{
		{name: "bare image", image: "tool", valid: true},
		{name: "tagged image", image: "tool:V1_rc.2", valid: true},
		{name: "nested repository", image: "team/sub_team/my--tool:v1", valid: true},
		{name: "registry with port", image: "registry.example.com:5000/team/tool:v1", valid: true},
		{name: "IPv6 registry", image: "[2001:db8::1]:5000/tool", valid: true},
		{name: "digest", image: "tool@sha256:" + digest, valid: true},
		{name: "tag and digest", image: "tool:v1@sha384:" + strings.Repeat("b", 96), valid: true},
		{name: "sha512 digest", image: "tool@sha512:" + strings.Repeat("c", 128), valid: true},
		{name: "URL", image: "https://registry.example.com/tool"},
		{name: "bad port", image: "registry.example.com:http/tool"},
		{name: "empty path segment", image: "team//tool"},
		{name: "uppercase repository", image: "registry.example.com/Tool"},
		{name: "whitespace", image: "tool name"},
		{name: "long repository", image: strings.Repeat("a", 256)},
		{name: "empty tag", image: "tool:"},
		{name: "long tag", image: "tool:" + strings.Repeat("a", 129)},
		{name: "empty digest", image: "tool@"},
		{name: "short digest", image: "tool@sha256:abcd"},
		{name: "non-hex digest", image: "tool@sha256:" + strings.Repeat("z", 64)},
		{name: "unsupported digest", image: "tool@other:" + digest},
		{name: "multiple digests", image: "tool@sha256:" + digest + "@sha256:" + digest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := (command.Config{Image: tt.image, Command: []string{"tool"}}).Validate()
			if tt.valid {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "image must be a valid container image reference")
		})
	}
}

func TestValidateServiceAccountTokenVolumeCollisions(t *testing.T) {
	const tokenVolume = "osmia-service-account-token"
	const tokenMountPath = "/var/run/secrets/kubernetes.io/serviceaccount"

	for _, tt := range []struct {
		name      string
		volume    engine.VolumeMount
		wantError string
	}{
		{
			name:      "volume name",
			volume:    engine.VolumeMount{Name: tokenVolume},
			wantError: "volume name",
		},
		{
			name:      "agent mount path",
			volume:    engine.VolumeMount{Name: "configured", MountPath: tokenMountPath},
			wantError: "mount_path",
		},
		{
			name:      "equivalent agent mount path",
			volume:    engine.VolumeMount{Name: "configured", MountPath: tokenMountPath + "/"},
			wantError: "mount_path",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := command.Config{
				Image:   "tool:v1",
				Command: []string{"tool"},
				Volumes: []engine.VolumeMount{tt.volume},
			}
			require.NoError(t, cfg.Validate())

			cfg.ServiceAccountToken = true
			err := cfg.Validate()
			require.ErrorContains(t, err, tt.wantError)
			require.ErrorContains(t, err, "service_account_token")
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

func TestBuildExecutionSpecResolvesRepositorySecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "osmia.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`engines:
  command:
    image: tool:v1
    command: [tool]
    repository_secrets:
      https://GITLAB.EXAMPLE.COM/group/Repo.git/: repo-auth
      https://gitlab.example.com/group/Other: other-auth
      https://gitlab.example.com:443/group/Repo: repo-auth
      https://gitlab.example.comk/group/Repo: repo-auth
    secret_key_refs:
      REPO_TOKEN: {per_repository: true, key: token}
      TOOL_TOKEN: {secret_name: tool-auth, key: token}
    sidecars:
      - name: session
        run_as_user: 10001
        secret_key_refs:
          SESSION_REPO_TOKEN: {per_repository: true, key: session-token}
          SESSION_TOKEN: {secret_name: session-auth, key: token}
`), 0o600))
	cfg, err := config.Load(path)
	require.NoError(t, err)
	eng := command.New(*cfg.Engines.Command)

	for _, tt := range []struct{ name, repo, secret, canonical string }{
		{"trailing slash", "https://gitlab.example.com/group/Repo.git/", "repo-auth", "https://gitlab.example.com/group/Repo"},
		{"userinfo", "https://example-user@gitlab.example.com/group/Repo", "", ""},
		{"plain HTTP", "http://gitlab.example.com/group/Repo", "", ""},
		{"Unicode host", "https://gitlab.example.comK/group/Repo", "", ""},
		{"encoded traversal", "https://gitlab.example.com/group/%2e%2e/Repo", "", ""},
		{"empty segment", "https://gitlab.example.com/group//Repo", "", ""},
		{"query", "https://gitlab.example.com/group/Repo?", "", ""},
		{"fragment", "https://gitlab.example.com/group/Repo#", "", ""},
		{"encoded separator", "https://gitlab.example.com/group%2FRepo", "", ""},
		{"explicit port", "https://gitlab.example.com:443/group/Repo.git", "repo-auth", "https://gitlab.example.com:443/group/Repo"},
		{"different port", "https://gitlab.example.com:444/group/Repo", "", ""},
		{"host and path", "gitlab.example.com/group/Repo", "", ""},
		{"another repository", "https://gitlab.example.com/group/Other", "other-auth", "https://gitlab.example.com/group/Other"},
		{"different path case", "https://gitlab.example.com/group/repo", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spec, err := eng.BuildExecutionSpec(engine.Task{RepoURL: tt.repo}, engine.EngineConfig{})
			if tt.secret == "" {
				require.ErrorIs(t, err, command.ErrNoRepositorySecret)
				require.Nil(t, spec)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.canonical, spec.Env["OSMIA_REPO_URL"])
			assert.Equal(t, map[string]engine.SecretKeyRef{
				"REPO_TOKEN": {SecretName: tt.secret, Key: "token"},
				"TOOL_TOKEN": {SecretName: "tool-auth", Key: "token"},
			}, spec.SecretKeyRefs)
			require.Len(t, spec.Sidecars, 1)
			assert.Equal(t, map[string]engine.SecretKeyRef{
				"SESSION_REPO_TOKEN": {SecretName: tt.secret, Key: "session-token"},
				"SESSION_TOKEN":      {SecretName: "session-auth", Key: "token"},
			}, spec.Sidecars[0].SecretKeyRefs)
		})
	}

	t.Run("missing mapping for sidecar only", func(t *testing.T) {
		sidecarOnly := *cfg.Engines.Command
		sidecarOnly.SecretKeyRefs = nil
		spec, err := command.New(sidecarOnly).BuildExecutionSpec(engine.Task{
			RepoURL: "https://gitlab.example.com/group/unmapped",
		}, engine.EngineConfig{})
		require.ErrorIs(t, err, command.ErrNoRepositorySecret)
		require.Nil(t, spec)
	})
}

func TestBuildExecutionSpecRejectsReadOnly(t *testing.T) {
	eng := command.New(command.Config{Image: "tool:v1", Command: []string{"tool"}})
	spec, err := eng.BuildExecutionSpec(engine.Task{
		RepoURL:       "https://gitlab.com/team/repo",
		ExecutionMode: engine.ModeReadOnly,
	}, engine.EngineConfig{})
	require.ErrorContains(t, err, "read_only")
	assert.Nil(t, spec)
}
