// Package jobbuilder translates engine ExecutionSpecs into Kubernetes
// batch/v1 Jobs with appropriate security contexts, volumes, and labels.

package jobbuilder

import (
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/unitaryai/osmia/internal/k8sname"
	"github.com/unitaryai/osmia/pkg/engine"
)

const (
	// annotationBackend signals which execution backend produced this job.
	annotationBackend = "osmia.io/execution-backend"
)

// DockerBuilder constructs Kubernetes Job objects annotated for local Docker
// execution. It implements the same controller.JobBuilder interface as the
// standard JobBuilder but marks jobs with a "local" backend annotation so
// that a local runner can identify and execute them via Docker instead of
// the Kubernetes API.
type DockerBuilder struct {
	namespace string
}

// NewDockerBuilder creates a DockerBuilder that produces Jobs in the given namespace.
func NewDockerBuilder(namespace string) *DockerBuilder {
	return &DockerBuilder{namespace: namespace}
}

// SupportsContextRepos reports that Docker jobs cannot mount context
// repositories: a local runner starts only the agent container, so the init
// containers that fetch them would never run. Nor would those that check
// out and scan a read_only task's workspace, so the controller uses it to
// refuse every review task before creating its run.
func (b *DockerBuilder) SupportsContextRepos() bool {
	return false
}

// Build translates an ExecutionSpec into a Kubernetes batch/v1.Job annotated
// with the local Docker execution backend. Security contexts, volumes, and
// resource requirements are preserved to maintain parity with production jobs.
func (b *DockerBuilder) Build(taskRunID string, engineName string, spec *engine.ExecutionSpec) (*batchv1.Job, error) {
	if len(spec.Sidecars) > 0 {
		return nil, fmt.Errorf("docker job builder does not support sidecars")
	}
	if spec.Image == "" {
		return nil, fmt.Errorf("execution spec missing required image")
	}
	if len(spec.Command) == 0 {
		return nil, fmt.Errorf("execution spec missing required command")
	}
	if spec.ContextRepos != nil && len(spec.ContextRepos.Repos) > 0 {
		// A local runner starts only the agent container, so the init
		// containers that fetch context repositories would never run.
		return nil, fmt.Errorf("context repositories are not supported by the local Docker backend")
	}
	if spec.Workspace != nil {
		// For the same reason, the checkout and scan of a read_only
		// task's workspace would never run.
		return nil, fmt.Errorf("read-only workspaces are not supported by the local Docker backend")
	}

	envVars := buildEnvVars(spec.Env)
	envVars = append(envVars, SecretKeyRefEnvVars(spec.SecretKeyRefs)...)
	envFromSources := buildEnvFromSources(spec.SecretEnv)
	volumes, volumeMounts, _ := buildVolumes(spec.Volumes)
	resources := buildResourceRequirements(spec.ResourceRequests, spec.ResourceLimits)

	backoffLimit := int32(0)
	runAsNonRoot := true
	runAsUser := defaultRunAsUser
	readOnlyRootFS := true
	activeDeadline := int64(spec.ActiveDeadlineSeconds)

	seccompProfile := &corev1.SeccompProfile{
		Type: corev1.SeccompProfileTypeRuntimeDefault,
	}

	jobName := k8sname.Label("osmia-", taskRunID)

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: b.namespace,
			Labels: map[string]string{
				labelApp:       labelAppValue,
				LabelTaskRunID: taskRunID,
				labelEngine:    engineName,
			},
			Annotations: map[string]string{
				annotationBackend: "local",
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: &backoffLimit,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						labelApp:       labelAppValue,
						LabelTaskRunID: taskRunID,
						labelEngine:    engineName,
					},
					Annotations: map[string]string{
						annotationBackend: "local",
					},
				},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Tolerations: []corev1.Toleration{
						{
							Key:      taintKey,
							Operator: corev1.TolerationOpExists,
							Effect:   corev1.TaintEffectNoSchedule,
						},
					},
					Containers: []corev1.Container{
						{
							Name:            containerName,
							Image:           spec.Image,
							ImagePullPolicy: PullPolicyFor(spec.Image),
							Command:         KubernetesCommand(spec),
							Env:             envVars,
							EnvFrom:         envFromSources,
							Resources:       resources,
							VolumeMounts:    volumeMounts,
							SecurityContext: &corev1.SecurityContext{
								RunAsNonRoot:             &runAsNonRoot,
								RunAsUser:                &runAsUser,
								ReadOnlyRootFilesystem:   &readOnlyRootFS,
								AllowPrivilegeEscalation: ptrBool(false),
								Capabilities: &corev1.Capabilities{
									Drop: []corev1.Capability{"ALL"},
								},
								SeccompProfile: seccompProfile,
							},
						},
					},
					Volumes: volumes,
				},
			},
		},
	}

	if spec.ActiveDeadlineSeconds > 0 {
		job.Spec.ActiveDeadlineSeconds = &activeDeadline
	}

	return job, nil
}
