// Package jobbuilder translates engine ExecutionSpecs into Kubernetes
// batch/v1 Jobs with appropriate security contexts, volumes, and labels.
package jobbuilder

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/unitaryai/osmia/internal/k8sname"
	"github.com/unitaryai/osmia/pkg/engine"
)

// LabelTaskRunID is the Kubernetes label key used to identify Jobs and Pods
// belonging to a given task run. It is exported so that the controller can
// list pods by this label when resolving pod names for log streaming.
const LabelTaskRunID = "osmia.io/task-run-id"

const (
	labelApp      = "app"
	labelAppValue = "osmia-agent"
	labelEngine   = "osmia.io/engine"

	// labelComponent and labelManagedBy are Kubernetes recommended labels that
	// identify agent pods for NetworkPolicy and other selectors.
	labelComponent = "app.kubernetes.io/component"
	labelManagedBy = "app.kubernetes.io/managed-by"
	componentAgent = "agent"
	managedByOsmia = "osmia"

	defaultRunAsUser int64 = 10000
	containerName          = "agent"
	taintKey               = "osmia.io/agent"

	serviceAccountTokenExpirySeconds int64 = 3600
)

// JobBuilder constructs Kubernetes Jobs from engine ExecutionSpecs.
type JobBuilder struct {
	namespace          string
	podAnnotations     map[string]string
	serviceAccountName string
	nodeSelector       map[string]string
}

// Option configures a JobBuilder.
type Option func(*JobBuilder)

// WithPodAnnotations adds annotations to every agent pod the builder
// creates. See MergePodAnnotations for precedence.
func WithPodAnnotations(annotations map[string]string) Option {
	return func(b *JobBuilder) {
		b.podAnnotations = annotations
	}
}

// WithServiceAccountName runs every agent pod the builder creates as the
// named service account. Empty leaves the namespace's default account.
func WithServiceAccountName(name string) Option {
	return func(b *JobBuilder) {
		b.serviceAccountName = name
	}
}

// WithNodeSelector places every agent pod the builder creates on nodes
// carrying these labels. Empty leaves the scheduler free to choose.
func WithNodeSelector(selector map[string]string) Option {
	return func(b *JobBuilder) {
		b.nodeSelector = selector
	}
}

// NewJobBuilder creates a new JobBuilder that creates Jobs in the given namespace.
func NewJobBuilder(namespace string, opts ...Option) *JobBuilder {
	b := &JobBuilder{namespace: namespace}
	for _, opt := range opts {
		opt(b)
	}
	return b
}

// Build translates an ExecutionSpec into a Kubernetes batch/v1.Job with
// security contexts, labels, tolerations, and resource limits applied.
func (b *JobBuilder) Build(taskRunID string, engineName string, spec *engine.ExecutionSpec) (*batchv1.Job, error) {
	if spec.Image == "" {
		return nil, fmt.Errorf("execution spec missing required image")
	}
	if len(spec.Command) == 0 {
		return nil, fmt.Errorf("execution spec missing required command")
	}

	envVars := buildEnvVars(spec.Env)
	envVars = append(envVars, SecretKeyRefEnvVars(spec.SecretKeyRefs)...)
	envFromSources := buildEnvFromSources(spec.SecretEnv)
	volumes, volumeMounts, bindings := buildVolumes(spec.Volumes)
	sidecars, err := buildSidecars(spec, bindings)
	if err != nil {
		return nil, err
	}
	resources := buildResourceRequirements(spec.ResourceRequests, spec.ResourceLimits)

	backoffLimit := int32(0)
	activeDeadline := int64(spec.ActiveDeadlineSeconds)

	// fsGroup must match runAsUser so that Kubernetes chowns PVC-backed volumes
	// (including subPath directories) to be group-writable by the container user.
	// Without this, freshly formatted EBS volumes are owned by root and the
	// non-root container cannot write to them.
	fsGroup := defaultRunAsUser

	jobName := k8sname.Label("osmia-", taskRunID)

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: b.namespace,
			Labels: map[string]string{
				labelApp:       labelAppValue,
				labelComponent: componentAgent,
				labelEngine:    engineName,
				labelManagedBy: managedByOsmia,
				LabelTaskRunID: taskRunID,
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: &backoffLimit,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						labelApp:       labelAppValue,
						labelComponent: componentAgent,
						labelEngine:    engineName,
						labelManagedBy: managedByOsmia,
						LabelTaskRunID: taskRunID,
					},
					Annotations: MergePodAnnotations(b.podAnnotations, nil),
				},
				Spec: corev1.PodSpec{
					ServiceAccountName:           b.serviceAccountName,
					AutomountServiceAccountToken: ptrBool(false),
					RestartPolicy:                corev1.RestartPolicyNever,
					NodeSelector:                 b.nodeSelector,
					SecurityContext: &corev1.PodSecurityContext{
						FSGroup: &fsGroup,
					},
					Tolerations: []corev1.Toleration{
						{
							Key:      taintKey,
							Operator: corev1.TolerationOpExists,
							Effect:   corev1.TaintEffectNoSchedule,
						},
					},
					InitContainers: sidecars,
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
							SecurityContext: containerSecurityContext(defaultRunAsUser, nil),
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
	if len(sidecars) > 0 {
		// Kubernetes would otherwise mount the same service account token into every container.
		job.Spec.Template.Spec.AutomountServiceAccountToken = ptrBool(false)
	}
	if spec.ServiceAccountToken {
		addServiceAccountToken(&job.Spec.Template.Spec)
	}
	if err := AddContextRepos(&job.Spec.Template.Spec, spec); err != nil {
		return nil, err
	}

	return job, nil
}

// addServiceAccountToken projects a short-lived API token into the agent
// container alone. Pod-level automount stays off, because Kubernetes would
// otherwise mount the token into every container, sidecars included.
func addServiceAccountToken(pod *corev1.PodSpec) {
	expiry := serviceAccountTokenExpirySeconds
	pod.Volumes = append(pod.Volumes, corev1.Volume{
		Name: engine.ServiceAccountTokenVolumeName,
		VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
			Sources: []corev1.VolumeProjection{
				{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: &expiry}},
				{ConfigMap: &corev1.ConfigMapProjection{
					LocalObjectReference: corev1.LocalObjectReference{Name: "kube-root-ca.crt"},
					Items:                []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}},
				}},
				{DownwardAPI: &corev1.DownwardAPIProjection{Items: []corev1.DownwardAPIVolumeFile{{
					Path:     "namespace",
					FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.namespace"},
				}}}},
			},
		}},
	})
	agent := &pod.Containers[0]
	agent.VolumeMounts = append(agent.VolumeMounts, corev1.VolumeMount{
		Name:      engine.ServiceAccountTokenVolumeName,
		MountPath: engine.ServiceAccountTokenMountPath,
		ReadOnly:  true,
	})
}

// KubernetesCommand escapes literal arguments before Kubernetes expands dollar references.
func KubernetesCommand(spec *engine.ExecutionSpec) []string {
	if !spec.LiteralCommand {
		return spec.Command
	}
	command := slices.Clone(spec.Command)
	for i, arg := range command {
		command[i] = strings.ReplaceAll(arg, "$", "$$")
	}
	return command
}

func containerSecurityContext(user int64, group *int64) *corev1.SecurityContext {
	return &corev1.SecurityContext{
		RunAsNonRoot:             ptrBool(true),
		RunAsUser:                &user,
		RunAsGroup:               group,
		ReadOnlyRootFilesystem:   ptrBool(true),
		AllowPrivilegeEscalation: ptrBool(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

func buildSidecars(spec *engine.ExecutionSpec, volumes map[string]volumeBinding) ([]corev1.Container, error) {
	var containers []corev1.Container
	restartPolicy := corev1.ContainerRestartPolicyAlways
	for _, sidecar := range spec.Sidecars {
		if sidecar.RunAsUser <= 0 {
			return nil, fmt.Errorf("sidecar %q requires a positive run_as_user", sidecar.Name)
		}
		image := cmp.Or(sidecar.Image, spec.Image)
		var mounts []corev1.VolumeMount
		for _, mount := range sidecar.VolumeMounts {
			volume, ok := volumes[mount.Name]
			if !ok {
				return nil, fmt.Errorf("sidecar %q references unknown volume %q", sidecar.Name, mount.Name)
			}
			mounts = append(mounts, corev1.VolumeMount{
				Name:      volume.name,
				MountPath: mount.MountPath,
				ReadOnly:  mount.ReadOnly || volume.readOnly,
			})
		}
		containers = append(containers, corev1.Container{
			Name:            sidecar.Name,
			Image:           image,
			ImagePullPolicy: PullPolicyFor(image),
			Command:         sidecar.Command,
			Env:             append(buildEnvVars(sidecar.Env), SecretKeyRefEnvVars(sidecar.SecretKeyRefs)...),
			Resources:       buildResourceRequirements(sidecar.ResourceRequests, sidecar.ResourceLimits),
			VolumeMounts:    mounts,
			SecurityContext: containerSecurityContext(sidecar.RunAsUser, sidecar.RunAsGroup),
			RestartPolicy:   &restartPolicy,
		})
	}
	return containers, nil
}

// SecretKeyRefEnvVars converts a map of secret key references into Kubernetes
// EnvVar entries using valueFrom.secretKeyRef. This allows an env var name to
// be mapped to a specific key inside a named Secret, without mounting the
// entire secret via envFrom.
func SecretKeyRefEnvVars(refs map[string]engine.SecretKeyRef) []corev1.EnvVar {
	if len(refs) == 0 {
		return nil
	}
	vars := make([]corev1.EnvVar, 0, len(refs))
	for envVarName, ref := range refs {
		vars = append(vars, corev1.EnvVar{
			Name: envVarName,
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: ref.SecretName},
					Key:                  ref.Key,
				},
			},
		})
	}
	return vars
}

// buildEnvVars converts a map of environment variables to Kubernetes EnvVar slice.
func buildEnvVars(env map[string]string) []corev1.EnvVar {
	if len(env) == 0 {
		return nil
	}
	vars := make([]corev1.EnvVar, 0, len(env))
	for k, v := range env {
		vars = append(vars, corev1.EnvVar{Name: k, Value: v})
	}
	return vars
}

// buildEnvFromSources converts a map of secret names to EnvFromSource slice.
// Each key in the map is the environment variable name and each value is the
// Kubernetes Secret name to source it from.
func buildEnvFromSources(secretEnv map[string]string) []corev1.EnvFromSource {
	if len(secretEnv) == 0 {
		return nil
	}
	sources := make([]corev1.EnvFromSource, 0, len(secretEnv))
	for _, secretName := range secretEnv {
		sources = append(sources, corev1.EnvFromSource{
			SecretRef: &corev1.SecretEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: secretName,
				},
			},
		})
	}
	return sources
}

type volumeBinding struct {
	name     string
	readOnly bool
}

// buildVolumes converts engine VolumeMount specs into K8s Volumes and VolumeMounts.
// The volume source is chosen in priority order: PVCName > ConfigMapName > emptyDir.
// When ConfigMapKey is also set alongside ConfigMapName, only that key is projected.
//
// PVC deduplication: when two mounts share the same PVCName, only one K8s Volume is
// emitted for that claim. Subsequent mounts reuse the first volume's name so that the
// kubelet volume manager sees a single PVC and can call NodePublishVolume once. Without
// this, the kubelet deadlocks when two Volume specs reference identical claims.
func buildVolumes(mounts []engine.VolumeMount) ([]corev1.Volume, []corev1.VolumeMount, map[string]volumeBinding) {
	if len(mounts) == 0 {
		return nil, nil, nil
	}
	// pvcVolumeName maps a PVC claim name to the first Volume name declared for it.
	pvcVolumeName := make(map[string]string)
	bindings := make(map[string]volumeBinding, len(mounts))
	volumes := make([]corev1.Volume, 0, len(mounts))
	volumeMounts := make([]corev1.VolumeMount, 0, len(mounts))
	for _, m := range mounts {
		binding := volumeBinding{name: m.Name}

		if m.PVCName != "" {
			if existing, ok := pvcVolumeName[m.PVCName]; ok {
				// Reuse the already-declared volume rather than emitting a duplicate.
				binding.name = existing
			} else {
				pvcVolumeName[m.PVCName] = m.Name
				volumes = append(volumes, corev1.Volume{
					Name: m.Name,
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
							ClaimName: m.PVCName,
						},
					},
				})
			}
		} else if m.ConfigMapName != "" {
			binding.readOnly = true
			cmSource := &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: m.ConfigMapName},
			}
			if m.ConfigMapKey != "" {
				cmSource.Items = []corev1.KeyToPath{
					{Key: m.ConfigMapKey, Path: m.ConfigMapKey},
				}
			}
			volumes = append(volumes, corev1.Volume{
				Name:         m.Name,
				VolumeSource: corev1.VolumeSource{ConfigMap: cmSource},
			})
		} else {
			volumes = append(volumes, corev1.Volume{
				Name:         m.Name,
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			})
		}

		bindings[m.Name] = binding
		if m.MountPath != "" {
			volumeMounts = append(volumeMounts, corev1.VolumeMount{
				Name:      binding.name,
				MountPath: m.MountPath,
				ReadOnly:  m.ReadOnly || binding.readOnly,
				SubPath:   m.SubPath,
			})
		}
	}
	return volumes, volumeMounts, bindings
}

// buildResourceRequirements converts engine Resources to K8s ResourceRequirements.
func buildResourceRequirements(requests, limits engine.Resources) corev1.ResourceRequirements {
	reqs := corev1.ResourceRequirements{}

	if requests.CPU != "" || requests.Memory != "" {
		reqs.Requests = corev1.ResourceList{}
		if requests.CPU != "" {
			reqs.Requests[corev1.ResourceCPU] = resource.MustParse(requests.CPU)
		}
		if requests.Memory != "" {
			reqs.Requests[corev1.ResourceMemory] = resource.MustParse(requests.Memory)
		}
	}

	if limits.CPU != "" || limits.Memory != "" {
		reqs.Limits = corev1.ResourceList{}
		if limits.CPU != "" {
			reqs.Limits[corev1.ResourceCPU] = resource.MustParse(limits.CPU)
		}
		if limits.Memory != "" {
			reqs.Limits[corev1.ResourceMemory] = resource.MustParse(limits.Memory)
		}
	}

	return reqs
}

func ptrBool(b bool) *bool {
	return &b
}
