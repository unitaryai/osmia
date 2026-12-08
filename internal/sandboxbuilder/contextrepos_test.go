package sandboxbuilder

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/pkg/engine"
)

const contextTokenSecret = "context-clone-token"

func TestBuildContextRepos(t *testing.T) {
	tests := []struct {
		name    string
		change  func(spec *engine.ExecutionSpec)
		wantErr string
	}{
		{name: "mounts them read-only", change: func(*engine.ExecutionSpec) {}},
		{
			name:    "refuses them when the agent also gets the clone Secret",
			change:  func(spec *engine.ExecutionSpec) { spec.SecretEnv["CLONE_TOKEN"] = contextTokenSecret },
			wantErr: "the agent would also get it",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := validSpec()
			spec.ContextRepos = &engine.ContextRepoMounts{
				Repos:     []engine.ContextRepo{{RepoURL: "https://git.example.com/acme/lib", Paths: []string{"docs"}}},
				Token:     &engine.SecretKeyRef{SecretName: contextTokenSecret, Key: "token"},
				TokenHost: "git.example.com",
			}
			tt.change(spec)

			job, err := New("osmia-agents", defaultSandboxConfig()).Build("tr-1", "claude-code", spec)

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			pod := job.Spec.Template.Spec
			require.Len(t, pod.InitContainers, 1)
			assert.Contains(t, pod.Containers[0].VolumeMounts, corev1.VolumeMount{
				Name:      "context-repos",
				MountPath: jobbuilder.ContextReposMountPath,
				ReadOnly:  true,
			})
		})
	}
}
