package jobbuilder

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/unitaryai/osmia/pkg/engine"
)

func TestBuildNativeSidecar(t *testing.T) {
	spec := validSpec()
	spec.SecretKeyRefs = map[string]engine.SecretKeyRef{"DRIVER_TOKEN": {SecretName: "driver-auth", Key: "token"}}
	spec.Volumes = append(spec.Volumes,
		engine.VolumeMount{Name: "socket", MountPath: "/run/session"},
		engine.VolumeMount{Name: "session-files"},
		engine.VolumeMount{Name: "settings", MountPath: "/settings", ConfigMapName: "tool-settings"},
	)
	group := int64(20002)
	spec.Sidecars = []engine.Sidecar{{
		Name:          "session",
		RunAsUser:     20001,
		RunAsGroup:    &group,
		Command:       []string{"/usr/bin/session", "serve"},
		Env:           map[string]string{"SESSION_MODE": "serve"},
		SecretKeyRefs: map[string]engine.SecretKeyRef{"SESSION_TOKEN": {SecretName: "session-auth", Key: "token"}},
		VolumeMounts: []engine.SidecarMount{
			{Name: "socket", MountPath: "/run/driver"},
			{Name: "session-files", MountPath: "/session", ReadOnly: true},
			{Name: "settings", MountPath: "/config"},
		},
		ResourceLimits: engine.Resources{Memory: "256Mi"},
	}}

	job, err := NewJobBuilder("osmia").Build("run-1", "command", spec)
	require.NoError(t, err)
	pod := job.Spec.Template.Spec
	require.Len(t, pod.Containers, 1)
	require.Len(t, pod.InitContainers, 1)
	require.Len(t, pod.Volumes, 4)
	assert.NotNil(t, pod.Volumes[1].EmptyDir)
	require.NotNil(t, pod.Volumes[3].ConfigMap)
	assert.Equal(t, "tool-settings", pod.Volumes[3].ConfigMap.Name)
	require.NotNil(t, pod.AutomountServiceAccountToken)
	assert.False(t, *pod.AutomountServiceAccountToken)
	assert.Equal(t, defaultRunAsUser, *pod.SecurityContext.FSGroup)

	agent, sidecar := pod.Containers[0], pod.InitContainers[0]
	assert.Equal(t, "agent", agent.Name)
	assert.Equal(t, "session", sidecar.Name)
	assert.Equal(t, spec.Image, sidecar.Image)
	require.NotNil(t, sidecar.RestartPolicy)
	assert.Equal(t, corev1.ContainerRestartPolicyAlways, *sidecar.RestartPolicy)
	assert.Equal(t, spec.Sidecars[0].Command, sidecar.Command)
	assert.Equal(t, resource.MustParse("256Mi"), sidecar.Resources.Limits[corev1.ResourceMemory])
	wantSecurity := agent.SecurityContext.DeepCopy()
	wantSecurity.RunAsUser = &spec.Sidecars[0].RunAsUser
	wantSecurity.RunAsGroup = &group
	assert.Equal(t, wantSecurity, sidecar.SecurityContext)

	assert.Equal(t, []corev1.VolumeMount{
		{Name: "workspace", MountPath: "/workspace"},
		{Name: "socket", MountPath: "/run/session"},
		{Name: "settings", MountPath: "/settings", ReadOnly: true},
	}, agent.VolumeMounts)
	assert.Equal(t, []corev1.VolumeMount{
		{Name: "socket", MountPath: "/run/driver"},
		{Name: "session-files", MountPath: "/session", ReadOnly: true},
		{Name: "settings", MountPath: "/config", ReadOnly: true},
	}, sidecar.VolumeMounts)
	require.Len(t, agent.EnvFrom, 1)
	assert.Empty(t, sidecar.EnvFrom)
	assert.Equal(t, "agent-secrets", agent.EnvFrom[0].SecretRef.Name)
	require.Len(t, agent.Env, 2)
	require.Len(t, sidecar.Env, 2)
	assert.Equal(t, "REPO_URL", agent.Env[0].Name)
	assert.Equal(t, "SESSION_MODE", sidecar.Env[0].Name)
	assert.Equal(t, "DRIVER_TOKEN", agent.Env[1].Name)
	assert.Equal(t, "driver-auth", agent.Env[1].ValueFrom.SecretKeyRef.Name)
	assert.Equal(t, "SESSION_TOKEN", sidecar.Env[1].Name)
	assert.Equal(t, "session-auth", sidecar.Env[1].ValueFrom.SecretKeyRef.Name)
}
