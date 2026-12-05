// Package command runs an installation-configured executable directly.
package command

import (
	_ "crypto/sha256" // Enable validation of SHA-256 image digests.
	_ "crypto/sha512" // Enable validation of SHA-384 and SHA-512 image digests.
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/distribution/reference"

	"github.com/unitaryai/osmia/pkg/engine"
)

// Name identifies the command engine in configuration and ticket labels.
const Name = "command"

// ShadowEnv identifies a controller-authorised shadow command invocation.
const ShadowEnv = "OSMIA_SHADOW"

// Config defines the executable and its container settings.
type Config struct {
	Image                 string                         `yaml:"image"`
	Command               []string                       `yaml:"command"`
	ShadowCommand         []string                       `yaml:"shadow_command,omitempty"`
	Env                   map[string]string              `yaml:"env,omitempty"`
	SecretKeyRefs         map[string]engine.SecretKeyRef `yaml:"secret_key_refs,omitempty"`
	ResourceRequests      engine.Resources               `yaml:"resource_requests,omitempty"`
	ResourceLimits        engine.Resources               `yaml:"resource_limits,omitempty"`
	ActiveDeadlineSeconds int                            `yaml:"active_deadline_seconds,omitempty"`
}

// Validate checks that the container can be configured with an image and argv.
func (c Config) Validate() error {
	if c.Image == "" {
		return fmt.Errorf("image is required")
	}
	if _, err := reference.Parse(c.Image); err != nil {
		return fmt.Errorf("image must be a valid container image reference")
	}
	if err := validateArgv("command", c.Command); err != nil {
		return err
	}
	if c.ShadowCommand != nil {
		if err := validateArgv("shadow_command", c.ShadowCommand); err != nil {
			return err
		}
	}
	if c.ActiveDeadlineSeconds < 0 {
		return fmt.Errorf("active_deadline_seconds must not be negative")
	}
	reserved := (engine.Task{}).Environment()
	reserved[ShadowEnv] = ""
	for name := range reserved {
		if _, exists := c.Env[name]; exists {
			return fmt.Errorf("env.%s is reserved for the task", name)
		}
		if _, exists := c.SecretKeyRefs[name]; exists {
			return fmt.Errorf("secret_key_refs.%s is reserved for the task", name)
		}
	}
	return nil
}

func validateArgv(field string, argv []string) error {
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
	if task.Shadow {
		return nil, fmt.Errorf("command engine does not support shadow mode")
	}
	env := task.Environment()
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
