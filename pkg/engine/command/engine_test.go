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

func TestBuildExecutionSpecRejectsReadOnly(t *testing.T) {
	eng := command.New(command.Config{Image: "tool:v1", Command: []string{"tool"}})
	spec, err := eng.BuildExecutionSpec(engine.Task{
		RepoURL:       "https://gitlab.com/team/repo",
		ExecutionMode: engine.ModeReadOnly,
	}, engine.EngineConfig{})
	require.ErrorContains(t, err, "read_only")
	assert.Nil(t, spec)
}
