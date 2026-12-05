package controller

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
)

func (r *Reconciler) restrictShadowCredentials(task engine.Task, engineName string, spec *engine.ExecutionSpec) error {
	if repo, err := url.Parse(task.RepoURL); err != nil || repo.User != nil {
		return fmt.Errorf("shadow mode requires a repository URL without embedded credentials")
	}
	requests, err := taskSecretRequests(task)
	if err != nil {
		return err
	}
	if len(requests) != 0 {
		return fmt.Errorf("shadow mode does not provide task-scoped credentials")
	}

	controllerSecrets := make(map[string]struct{})
	add := func(config map[string]any) {
		if name, ok := config["token_secret"].(string); ok && name != "" {
			controllerSecrets[name] = struct{}{}
		}
	}
	add(r.config.SCM.Config)
	add(r.config.Ticketing.Config)
	add(r.config.Approval.Config)
	for _, backend := range r.config.SCM.Backends {
		add(backend.Config)
	}
	for _, channel := range r.config.Notifications.Channels {
		if channel.Backend == "slack" {
			add(channel.Config)
		}
	}

	for envName := range spec.Env {
		if shadowCredentialEnv(envName) {
			return fmt.Errorf("engine requires SCM or Slack configuration, which is unavailable in shadow mode")
		}
	}
	var commandRefs map[string]engine.SecretKeyRef
	if cfg := r.config.Engines.Command; engineName == command.Name && cfg != nil && len(cfg.ShadowCommand) != 0 {
		commandRefs = cfg.SecretKeyRefs
	}
	for name, ref := range spec.SecretKeyRefs {
		configuredRef, configured := commandRefs[name]
		isOperatorRef := configured && configuredRef == ref
		_, blocked := controllerSecrets[ref.SecretName]
		if blocked || (!shadowModelCredential(name) && !isOperatorRef) {
			return fmt.Errorf("engine requests a credential outside the model credentials allowed in shadow mode")
		}
	}
	for name, secret := range spec.SecretEnv {
		if _, blocked := controllerSecrets[secret]; blocked || !shadowModelCredential(name) {
			return fmt.Errorf("engine requests a credential outside the model credentials allowed in shadow mode")
		}
		if spec.SecretKeyRefs == nil {
			spec.SecretKeyRefs = make(map[string]engine.SecretKeyRef)
		}
		// Select only the requested key. Importing the entire Secret could
		// also expose unrelated credentials stored alongside the model key.
		spec.SecretKeyRefs[name] = engine.SecretKeyRef{SecretName: secret, Key: name}
	}
	spec.SecretEnv = nil
	return nil
}

func shadowModelCredential(name string) bool {
	switch name {
	case "ANTHROPIC_API_KEY", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "GOOGLE_API_KEY", "OPENAI_API_KEY":
		return true
	default:
		return false
	}
}

func shadowCredentialEnv(name string) bool {
	name = strings.ToUpper(name)
	for _, prefix := range []string{"GITHUB_", "GITLAB_", "GH_", "GLAB_", "GIT_ASKPASS", "GIT_TOKEN", "SLACK_", "OSMIA_PLUGIN_TOKEN_"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}
