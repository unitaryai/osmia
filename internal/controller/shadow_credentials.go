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

	for envName, value := range spec.Env {
		if shadowCredentialEnv(envName) && !shadowPublicSCMOrigin(envName, value) {
			return fmt.Errorf("engine requires SCM or Slack configuration, which is unavailable in shadow mode")
		}
	}

	controllerSecrets := r.controllerCredentialSecrets()
	isCommand := engineName == command.Name
	var commandRefs map[string]engine.SecretKeyRef
	if isCommand {
		commandRefs = r.config.Engines.Command.SecretKeyRefs
		// Claude's model Secret is available to Claude, but the controller
		// also reads it to select the API key and must withhold it from commands.
		if claude := r.config.Engines.ClaudeCode; claude != nil && claude.Auth.APIKeySecret != "" {
			controllerSecrets[claude.Auth.APIKeySecret] = struct{}{}
		}
		if len(spec.SecretEnv) != 0 {
			return fmt.Errorf("shadow commands require configured secret key references")
		}
	}
	for name, ref := range spec.SecretKeyRefs {
		allowed := engine.IsModelCredentialEnv(name)
		if isCommand {
			configuredRef, configured := commandRefs[name]
			allowed = configured && configuredRef == ref
		}
		_, blocked := controllerSecrets[ref.SecretName]
		if shadowCredentialEnv(name) {
			return fmt.Errorf("engine requests an SCM or Slack secret reference, which is unavailable in shadow mode")
		}
		if blocked || !allowed {
			return fmt.Errorf("engine requests a credential outside the model credentials allowed in shadow mode")
		}
	}
	for name, secret := range spec.SecretEnv {
		if _, blocked := controllerSecrets[secret]; blocked || !engine.IsModelCredentialEnv(name) {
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

func (r *Reconciler) controllerCredentialSecrets() map[string]struct{} {
	cfg := r.config
	names := make(map[string]struct{})
	add := func(name string) {
		if name != "" {
			names[name] = struct{}{}
		}
	}
	addConfig := func(fields map[string]any) {
		for key, value := range fields {
			if name, ok := value.(string); ok && strings.HasSuffix(key, "_secret") {
				add(name)
			}
		}
	}
	for _, fields := range []map[string]any{
		cfg.Approval.Config, cfg.Review.Config, cfg.SCM.Config, cfg.Secrets.Config, cfg.Ticketing.Config,
	} {
		addConfig(fields)
	}
	for _, backend := range cfg.SCM.Backends {
		addConfig(backend.Config)
	}
	for _, backend := range cfg.SecretResolver.Backends {
		addConfig(backend.Config)
	}
	for _, channel := range cfg.Notifications.Channels {
		addConfig(channel.Config)
	}
	add(cfg.Callbacks.SigningSecret)
	add(cfg.ReviewTasks.SigningSecret)
	add(cfg.CodeReview.TokenSecret)
	add(cfg.IncidentTriage.IncidentIOAPIKeySecret)
	add(cfg.IncidentTriage.SlackTokenSecret)
	return names
}

func shadowPublicSCMOrigin(name, value string) bool {
	if name != "GITLAB_URL" {
		return false
	}
	origin, err := url.Parse(value)
	return err == nil && (origin.Scheme == "https" || origin.Scheme == "http") &&
		origin.Hostname() != "" && origin.User == nil &&
		(origin.EscapedPath() == "" || origin.EscapedPath() == "/") &&
		origin.RawQuery == "" && !origin.ForceQuery && origin.Fragment == ""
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
