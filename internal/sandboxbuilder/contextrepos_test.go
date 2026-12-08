package sandboxbuilder

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/pkg/engine"
)

func TestBuildMountsContextReposReadOnly(t *testing.T) {
	spec := validSpec()
	spec.ContextRepos = &engine.ContextRepoMounts{
		Repos:     []engine.ContextRepo{{RepoURL: "https://git.example.com/acme/lib", Paths: []string{"docs"}}},
		Token:     &engine.SecretKeyRef{SecretName: "context-clone-token", Key: "token"},
		TokenHost: "git.example.com",
	}

	job, err := New("osmia-agents", defaultSandboxConfig()).Build("tr-1", "claude-code", spec)

	require.NoError(t, err)
	pod := job.Spec.Template.Spec
	require.Len(t, pod.InitContainers, 1)
	assert.Contains(t, pod.Containers[0].VolumeMounts, corev1.VolumeMount{
		Name:      "context-repos",
		MountPath: jobbuilder.ContextReposMountPath,
		ReadOnly:  true,
	})
}
