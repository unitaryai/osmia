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

func TestBuildNativeSidecar(t *testing.T) {
	const yaml = `execution:
  backend: job
engines:
  default: command
  command:
    image: tool:v1
    command: [driver]
    secret_key_refs:
      DRIVER_TOKEN: {secret_name: driver-auth, key: token}
    volumes:
      - {name: socket, mount_path: /run/session}
      - {name: session-files}
      - {name: settings, mount_path: /settings, configmap_name: tool-settings}
    sidecars:
      - name: session
        run_as_user: 20001
        run_as_group: 20002
        env: {SESSION_MODE: serve}
        secret_key_refs:
          SESSION_TOKEN: {secret_name: session-auth, key: token}
        volume_mounts:
          - {name: socket, mount_path: /run/driver}
          - {name: session-files, mount_path: /session, read_only: true}
          - {name: settings, mount_path: /config}
`
	path := filepath.Join(t.TempDir(), "osmia.yaml")
	require.NoError(t, os.WriteFile(path, []byte(yaml), 0o600))
	cfg, err := config.Load(path)
	require.NoError(t, err)
	spec, err := command.New(*cfg.Engines.Command).BuildExecutionSpec(engine.Task{}, engine.EngineConfig{})
	require.NoError(t, err)
	spec.SecretEnv = map[string]string{"DRIVER_CONFIG": "driver-config"}

	job, err := NewJobBuilder("osmia").Build("run-1", "command", spec)
	require.NoError(t, err)
	pod := job.Spec.Template.Spec
	require.Len(t, pod.Containers, 1)
	require.Len(t, pod.InitContainers, 1)
	assert.Contains(t, pod.Volumes, corev1.Volume{
		Name: "session-files", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	})
	assert.Equal(t, ptrBool(false), pod.AutomountServiceAccountToken)
	require.NotNil(t, pod.SecurityContext)
	fsGroup := defaultRunAsUser
	assert.Equal(t, &fsGroup, pod.SecurityContext.FSGroup)

	agent, sidecar := pod.Containers[0], pod.InitContainers[0]
	restart := corev1.ContainerRestartPolicyAlways
	assert.Equal(t, &restart, sidecar.RestartPolicy)
	user, group := int64(20001), int64(20002)
	require.NotNil(t, agent.SecurityContext)
	wantSecurity := agent.SecurityContext.DeepCopy()
	wantSecurity.RunAsUser, wantSecurity.RunAsGroup = &user, &group
	assert.Equal(t, wantSecurity, sidecar.SecurityContext)
	assert.ElementsMatch(t, []corev1.VolumeMount{
		{Name: "socket", MountPath: "/run/session"},
		{Name: "settings", MountPath: "/settings", ReadOnly: true},
	}, agent.VolumeMounts)
	assert.ElementsMatch(t, []corev1.VolumeMount{
		{Name: "socket", MountPath: "/run/driver"},
		{Name: "session-files", MountPath: "/session", ReadOnly: true},
		{Name: "settings", MountPath: "/config", ReadOnly: true},
	}, sidecar.VolumeMounts)
	driverToken := corev1.EnvVar{Name: "DRIVER_TOKEN", ValueFrom: &corev1.EnvVarSource{
		SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "driver-auth"}, Key: "token"},
	}}
	sessionToken := corev1.EnvVar{Name: "SESSION_TOKEN", ValueFrom: &corev1.EnvVarSource{
		SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "session-auth"}, Key: "token"},
	}}
	assert.Contains(t, agent.Env, driverToken)
	assert.NotContains(t, agent.Env, sessionToken)
	assert.ElementsMatch(t, []corev1.EnvVar{{Name: "SESSION_MODE", Value: "serve"}, sessionToken}, sidecar.Env)
	assert.Empty(t, sidecar.EnvFrom)
}
