// Package command runs an installation-configured executable directly.
package command

import (
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/unitaryai/osmia/pkg/engine"
)

// Name identifies the command engine in configuration and ticket labels.
const Name = engine.CommandName

// ShadowEnv identifies a controller-authorised shadow command invocation.
const ShadowEnv = "OSMIA_SHADOW"

// Config defines the executable and its container settings.
type Config struct {
	Image                 string                         `yaml:"image"`
	Command               []string                       `yaml:"command"`
	ShadowCommand         []string                       `yaml:"shadow_command,omitempty"`
	Env                   map[string]string              `yaml:"env,omitempty"`
	SecretKeyRefs         map[string]engine.SecretKeyRef `yaml:"secret_key_refs,omitempty"`
	ShadowSecretKeyRefs   map[string]engine.SecretKeyRef `yaml:"shadow_secret_key_refs,omitempty"`
	RepositorySecrets     map[string]string              `yaml:"repository_secrets,omitempty"`
	ResourceRequests      engine.Resources               `yaml:"resource_requests,omitempty"`
	ResourceLimits        engine.Resources               `yaml:"resource_limits,omitempty"`
	Volumes               []engine.VolumeMount           `yaml:"volumes,omitempty"`
	Sidecars              []engine.Sidecar               `yaml:"sidecars,omitempty"`
	ActiveDeadlineSeconds int                            `yaml:"active_deadline_seconds,omitempty"`
	// ServiceAccountToken gives the command container, but not its sidecars,
	// a Kubernetes API token for the pod's service account, mounted read-only.
	ServiceAccountToken bool `yaml:"service_account_token,omitempty"`
	// MaxRetries is how many times a failed live run that starts on this
	// engine is relaunched. Unset keeps the default of one.
	MaxRetries *int `yaml:"max_retries,omitempty"`
}

// UnmarshalYAML rejects unknown keys in the command engine configuration.
func (c *Config) UnmarshalYAML(value *yaml.Node) error {
	type plain Config
	decoded := struct {
		*plain  `yaml:",inline"`
		Unknown map[string]yaml.Node `yaml:",inline"`
	}{plain: (*plain)(c)}
	if err := value.Decode(&decoded); err != nil {
		return err
	}
	if keys := slices.Sorted(maps.Keys(decoded.Unknown)); len(keys) > 0 {
		return fmt.Errorf("engines.command: unknown key %q", keys[0])
	}
	return nil
}

// Validate checks the command and pod configuration.
func (c Config) Validate() error {
	if c.Image == "" {
		return fmt.Errorf("image is required")
	}
	if !validImageReference(c.Image) {
		return fmt.Errorf("image must be a valid container image reference")
	}
	if err := ValidateArgv("command", c.Command); err != nil {
		return err
	}
	if c.ShadowCommand != nil {
		if err := ValidateArgv("shadow_command", c.ShadowCommand); err != nil {
			return err
		}
	}
	if c.ActiveDeadlineSeconds < 0 {
		return fmt.Errorf("active_deadline_seconds must not be negative")
	}
	if c.MaxRetries != nil && *c.MaxRetries < 0 {
		return fmt.Errorf("max_retries must not be negative")
	}
	reserved := append(engine.TaskEnvironmentKeys(), ShadowEnv, MergeRequestURLEnv, MergeSHAEnv)
	reserved = append(reserved, slices.Sorted(maps.Keys(followUpEnvironment(engine.Task{})))...)
	for _, name := range reserved {
		if _, exists := c.Env[name]; exists {
			return fmt.Errorf("env.%s is reserved for the task", name)
		}
		if _, exists := c.SecretKeyRefs[name]; exists {
			return fmt.Errorf("secret_key_refs.%s is reserved for the task", name)
		}
		if _, exists := c.ShadowSecretKeyRefs[name]; exists {
			return fmt.Errorf("shadow_secret_key_refs.%s is reserved for the task", name)
		}
	}
	if err := c.validateRepositorySecrets(); err != nil {
		return err
	}
	return c.validatePodVolumes()
}

func (c Config) validatePodVolumes() error {
	volumes := make(map[string]struct{}, len(c.Volumes))
	for _, volume := range c.Volumes {
		if len(validation.IsDNS1123Label(volume.Name)) > 0 {
			return fmt.Errorf("volume name must be a DNS label")
		}
		if c.ServiceAccountToken && volume.Name == engine.ServiceAccountTokenVolumeName {
			return fmt.Errorf("volume name %q is reserved when service_account_token is enabled", volume.Name)
		}
		if _, exists := volumes[volume.Name]; exists {
			return fmt.Errorf("duplicate volume name %q", volume.Name)
		}
		if volume.PVCName != "" || volume.SubPath != "" {
			return fmt.Errorf("volume %q: pvc_name and sub_path are unsupported", volume.Name)
		}
		if volume.MountPath != "" && !path.IsAbs(volume.MountPath) {
			return fmt.Errorf("volume %q mount_path must be absolute", volume.Name)
		}
		if c.ServiceAccountToken && path.Clean(volume.MountPath) == engine.ServiceAccountTokenMountPath {
			return fmt.Errorf("volume %q mount_path %q is reserved when service_account_token is enabled", volume.Name, volume.MountPath)
		}
		volumes[volume.Name] = struct{}{}
	}

	names := map[string]struct{}{"agent": {}}
	for _, sidecar := range c.Sidecars {
		if len(validation.IsDNS1123Label(sidecar.Name)) > 0 {
			return fmt.Errorf("sidecar name must be a DNS label")
		}
		if _, exists := names[sidecar.Name]; exists {
			return fmt.Errorf("duplicate or reserved sidecar name %q", sidecar.Name)
		}
		if err := validateSidecar(sidecar, volumes); err != nil {
			return fmt.Errorf("sidecar %q: %w", sidecar.Name, err)
		}
		names[sidecar.Name] = struct{}{}
	}
	return nil
}

func validateSidecar(sidecar engine.Sidecar, volumes map[string]struct{}) error {
	if sidecar.RunAsUser <= 0 {
		return fmt.Errorf("run_as_user must be positive")
	}
	if sidecar.RunAsGroup != nil && *sidecar.RunAsGroup < 0 {
		return fmt.Errorf("run_as_group must not be negative")
	}
	if sidecar.Image != "" {
		if !validImageReference(sidecar.Image) {
			return fmt.Errorf("image must be a valid container image reference")
		}
	}
	if len(sidecar.Command) > 0 {
		if err := ValidateArgv("command", sidecar.Command); err != nil {
			return err
		}
	}
	for _, mount := range sidecar.VolumeMounts {
		if _, exists := volumes[mount.Name]; !exists {
			return fmt.Errorf("unknown volume %q", mount.Name)
		}
		if !path.IsAbs(mount.MountPath) {
			return fmt.Errorf("volume %q mount_path must be absolute", mount.Name)
		}
	}
	return nil
}

const (
	// MergeRequestURLEnv identifies the merged request for a release.
	MergeRequestURLEnv = "OSMIA_MERGE_REQUEST_URL"
	// MergeSHAEnv identifies the commit to release.
	MergeSHAEnv = "OSMIA_MERGE_SHA"
)

// ValidateArgv requires an executable and arguments that can be passed to it.
func ValidateArgv(field string, argv []string) error {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return fmt.Errorf("%s must contain an executable", field)
	}
	for i, arg := range argv {
		if strings.ContainsRune(arg, 0) {
			return fmt.Errorf("%s argument %d contains a null byte", field, i)
		}
	}
	return nil
}

// Engine runs the configured command for each selected task.
type Engine struct {
	config            Config
	repositorySecrets map[string]string
}

// New returns an engine using the validated configuration.
func New(config Config) *Engine {
	repositorySecrets, _ := config.repositorySecretsByURL()
	return &Engine{config: config, repositorySecrets: repositorySecrets}
}

// Name returns the engine identifier.
func (*Engine) Name() string { return Name }

// InterfaceVersion returns the supported ExecutionEngine interface version.
func (*Engine) InterfaceVersion() int { return 1 }

// StreamFormat returns the command's NDJSON format.
func (*Engine) StreamFormat() engine.StreamFormat { return engine.StreamFormatCommand }

// BuildPrompt returns an empty prompt because the command takes task environment variables.
func (*Engine) BuildPrompt(engine.Task) (string, error) { return "", nil }

// BuildExecutionSpec combines the task environment with the configured container settings.
func (e *Engine) BuildExecutionSpec(task engine.Task, config engine.EngineConfig) (*engine.ExecutionSpec, error) {
	if task.Shadow {
		return nil, fmt.Errorf("command engine does not support shadow mode")
	}
	if task.ExecutionMode == engine.ModeReadOnly {
		return nil, fmt.Errorf("the command engine does not support execution mode %q", task.ExecutionMode)
	}

	var repositorySecret string
	if e.config.UsesRepositorySecrets() {
		canonical, selected, err := repositorySecretFor(task.RepoURL, e.repositorySecrets)
		if err != nil {
			return nil, err
		}
		repositorySecret = selected
		task.RepoURL = canonical
	}
	sidecars := slices.Clone(e.config.Sidecars)
	for i := range sidecars {
		sidecars[i].SecretKeyRefs = ResolveSecretRefs(sidecars[i].SecretKeyRefs, repositorySecret)
		sidecars[i].ShadowSecretKeyRefs = nil
	}

	env := task.Environment()
	if task.ReviewCommentsPath != "" {
		maps.Copy(env, followUpEnvironment(task))
	}
	maps.Copy(env, e.config.Env)

	deadline := e.config.ActiveDeadlineSeconds
	if deadline == 0 || (config.TimeoutSeconds > 0 && deadline > config.TimeoutSeconds) {
		deadline = config.TimeoutSeconds
	}

	return &engine.ExecutionSpec{
		Image:                 e.config.Image,
		Command:               slices.Clone(e.config.Command),
		Env:                   env,
		SecretKeyRefs:         ResolveSecretRefs(e.config.SecretKeyRefs, repositorySecret),
		ResourceRequests:      e.config.ResourceRequests,
		ResourceLimits:        e.config.ResourceLimits,
		Volumes:               slices.Clone(e.config.Volumes),
		Sidecars:              sidecars,
		ActiveDeadlineSeconds: deadline,
		ServiceAccountToken:   e.config.ServiceAccountToken,
	}, nil
}

func followUpEnvironment(task engine.Task) map[string]string {
	// Kubernetes expands dollar references in literal environment values.
	return map[string]string{
		"OSMIA_BRANCH":               strings.ReplaceAll(task.PriorBranchName, "$", "$$"),
		"OSMIA_FOLLOW_UP":            "true",
		"OSMIA_HEAD_SHA":             strings.ReplaceAll(task.ReviewHeadSHA, "$", "$$"),
		"OSMIA_PRIOR_MR_URL":         strings.ReplaceAll(task.PriorMergeRequestURL, "$", "$$"),
		"OSMIA_REVIEW_COMMENTS_PATH": task.ReviewCommentsPath,
	}
}
