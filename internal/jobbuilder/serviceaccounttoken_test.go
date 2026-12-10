package jobbuilder

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
)

func TestBuildCommandServiceAccountToken(t *testing.T) {
	const commandConfig = `execution:
  backend: job
  service_account_name: osmia-agent
engines:
  default: command
  command:
    image: tool:v1
    command: [driver]
    volumes:
      - {name: socket, mount_path: /run/session}
    sidecars:
      - name: session
        run_as_user: 20001
        volume_mounts:
          - {name: socket, mount_path: /run/session}
`
	tokenMount := corev1.VolumeMount{
		Name:      "osmia-service-account-token",
		MountPath: "/var/run/secrets/kubernetes.io/serviceaccount",
		ReadOnly:  true,
	}

	for _, tt := range []struct {
		name    string
		setting string
		want    bool
	}{
		{name: "off by default", want: false},
		{name: "on mounts the token in the agent only", setting: "    service_account_token: true\n", want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "osmia.yaml")
			require.NoError(t, os.WriteFile(path, []byte(commandConfig+tt.setting), 0o600))
			cfg, err := config.Load(path)
			require.NoError(t, err)
			spec, err := command.New(*cfg.Engines.Command).BuildExecutionSpec(engine.Task{}, engine.EngineConfig{})
			require.NoError(t, err)

			job, err := NewJobBuilder("osmia").Build("run-1", "command", spec)
			require.NoError(t, err)
			pod := job.Spec.Template.Spec
			require.Len(t, pod.Containers, 1)
			require.Len(t, pod.InitContainers, 1)
			for _, container := range pod.InitContainers {
				for _, mount := range container.VolumeMounts {
					assert.NotEqual(t, tokenMount.Name, mount.Name, "init container %q", container.Name)
				}
			}

			projected := projectedVolumes(pod.Volumes)
			if !tt.want {
				assert.Empty(t, projected)
				assert.NotContains(t, pod.Containers[0].VolumeMounts, tokenMount)
				return
			}
			assert.Contains(t, pod.Containers[0].VolumeMounts, tokenMount)
			expiry := int64(3600)
			assert.Equal(t, []corev1.Volume{{
				Name: tokenMount.Name,
				VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
					{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: &expiry}},
					{ConfigMap: &corev1.ConfigMapProjection{
						LocalObjectReference: corev1.LocalObjectReference{Name: "kube-root-ca.crt"},
						Items:                []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}},
					}},
					{DownwardAPI: &corev1.DownwardAPIProjection{Items: []corev1.DownwardAPIVolumeFile{{
						Path:     "namespace",
						FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.namespace"},
					}}}},
				}}},
			}}, projected)
		})
	}
}

func projectedVolumes(volumes []corev1.Volume) []corev1.Volume {
	var projected []corev1.Volume
	for _, volume := range volumes {
		if volume.Projected != nil {
			projected = append(projected, volume)
		}
	}
	return projected
}
