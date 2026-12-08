// Package command runs an installation-configured executable directly.
package command

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/unitaryai/osmia/pkg/engine"
)

// Name identifies the command engine in configuration and ticket labels.
const Name = "command"

// Config defines the executable and its container settings.
type Config struct {
	Image                 string                         `yaml:"image"`
	Command               []string                       `yaml:"command"`
	Env                   map[string]string              `yaml:"env,omitempty"`
	SecretKeyRefs         map[string]engine.SecretKeyRef `yaml:"secret_key_refs,omitempty"`
	ResourceRequests      engine.Resources               `yaml:"resource_requests,omitempty"`
	ResourceLimits        engine.Resources               `yaml:"resource_limits,omitempty"`
	ActiveDeadlineSeconds int                            `yaml:"active_deadline_seconds,omitempty"`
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

// Validate checks that the container can be configured with an image and argv.
func (c Config) Validate() error {
	if c.Image == "" {
		return fmt.Errorf("image is required")
	}
	if !validImageReference(c.Image) {
		return fmt.Errorf("image must be a valid container image reference")
	}
	if len(c.Command) == 0 || strings.TrimSpace(c.Command[0]) == "" {
		return fmt.Errorf("command must contain an executable")
	}
	for i, arg := range c.Command {
		if strings.ContainsRune(arg, 0) {
			return fmt.Errorf("command argument %d contains a null byte", i)
		}
	}
	if c.ActiveDeadlineSeconds < 0 {
		return fmt.Errorf("active_deadline_seconds must not be negative")
	}
	reserved := append(engine.TaskEnvironmentKeys(), slices.Sorted(maps.Keys(followUpEnvironment(engine.Task{})))...)
	for _, name := range reserved {
		if _, exists := c.Env[name]; exists {
			return fmt.Errorf("env.%s is reserved for the task", name)
		}
		if _, exists := c.SecretKeyRefs[name]; exists {
			return fmt.Errorf("secret_key_refs.%s is reserved for the task", name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.SecretKeyRefs)) {
		ref := c.SecretKeyRefs[name]
		if strings.TrimSpace(ref.SecretName) == "" {
			return fmt.Errorf("secret_key_refs.%s.secret_name is required", name)
		}
		if strings.TrimSpace(ref.Key) == "" {
			return fmt.Errorf("secret_key_refs.%s.key is required", name)
		}
	}
	return nil
}

// Engine runs the configured command for each selected task.
type Engine struct {
	config Config
}

// New returns an engine using the validated configuration.
func New(config Config) *Engine {
	return &Engine{config: config}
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
	if task.ExecutionMode == engine.ModeReadOnly {
		return nil, fmt.Errorf("the command engine does not support execution mode %q", task.ExecutionMode)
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
		SecretKeyRefs:         maps.Clone(e.config.SecretKeyRefs),
		ResourceRequests:      e.config.ResourceRequests,
		ResourceLimits:        e.config.ResourceLimits,
		ActiveDeadlineSeconds: deadline,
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
