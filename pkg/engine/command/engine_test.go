package command_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
)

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
		{"git suffix", "https://gitlab.example.com/group/Repo.git", "repo-auth", "https://gitlab.example.com/group/Repo"},
		{"trailing slash", "https://gitlab.example.com/group/Repo.git/", "repo-auth", "https://gitlab.example.com/group/Repo"},
		{"upper-case host", "https://GITLAB.EXAMPLE.COM/group/Repo", "repo-auth", "https://gitlab.example.com/group/Repo"},
		{"userinfo", "https://example-user@gitlab.example.com/group/Repo", "", ""},
		{"plain HTTP", "http://gitlab.example.com/group/Repo", "", ""},
		{"Unicode host", "https://gitlab.example.comK/group/Repo", "", ""},
		{"encoded traversal", "https://gitlab.example.com/group/%2e%2e/Repo", "", ""},
		{"dot segment", "https://gitlab.example.com/group/./Repo", "", ""},
		{"empty segment", "https://gitlab.example.com/group//Repo", "", ""},
		{"multiple trailing slashes", "https://gitlab.example.com/group/Repo//", "", ""},
		{"query", "https://gitlab.example.com/group/Repo?", "", ""},
		{"fragment", "https://gitlab.example.com/group/Repo#", "", ""},
		{"encoded separator", "https://gitlab.example.com/group%2FRepo", "", ""},
		{"explicit port", "https://gitlab.example.com:443/group/Repo.git", "repo-auth", "https://gitlab.example.com:443/group/Repo"},
		{"different port", "https://gitlab.example.com:444/group/Repo", "", ""},
		{"host and path", "gitlab.example.com/group/Repo", "", ""},
		{"another repository", "https://gitlab.example.com/group/Other", "other-auth", "https://gitlab.example.com/group/Other"},
		{"unmapped repository", "https://gitlab.example.com/group/unmapped", "", ""},
		{"different path case", "https://gitlab.example.com/group/repo", "", ""},
		{"different host", "https://gitlab.example.com@other.example.com/group/Repo", "", ""},
		{"ambiguous authority", "example::user@gitlab.example.com/group/Repo", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spec, err := eng.BuildExecutionSpec(engine.Task{RepoURL: tt.repo}, engine.EngineConfig{})
			if tt.secret == "" {
				require.ErrorIs(t, err, command.ErrNoRepositorySecret)
				require.Nil(t, spec)
				return
			}
			require.NoError(t, err)
			assert.True(t, spec.Env["OSMIA_REPO_URL"] == tt.canonical, "Job must receive the canonical repository URL")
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
