package controller

import (
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
)

func validateShadowRepository(repoURL string) error {
	if repo, err := url.Parse(repoURL); err != nil || repo.User != nil {
		return fmt.Errorf("shadow mode requires a repository URL without embedded credentials")
	}
	return validateRepositoryURLForStorage(repoURL)
}

func (r *Reconciler) restrictShadowCredentials(task engine.Task, engineName string, spec *engine.ExecutionSpec) error {
	requests, err := taskSecretRequests(task)
	if err != nil {
		return err
	}
	if len(requests) != 0 {
		return fmt.Errorf("shadow mode does not provide task-scoped credentials")
	}

	controllerSecrets := r.controllerCredentialSecrets()
	isCommand := engineName == command.Name
	var commandRefs, shadowRefs map[string]engine.SecretKeyRef
	var liveSecretRefs map[engine.SecretKeyRef]struct{}
	var repositorySecret string
	if isCommand {
		cfg := r.config.Engines.Command
		commandRefs = cfg.SecretKeyRefs
		shadowRefs = cfg.ShadowSecretKeyRefs
		if cfg.UsesRepositorySecrets() || cfg.UsesShadowRepositorySecrets() {
			var canonical string
			canonical, repositorySecret, err = cfg.ResolveRepositorySecret(task.RepoURL)
			if err != nil {
				return err
			}
			spec.Env["OSMIA_REPO_URL"] = canonical
		}
		liveSecretRefs = resolvedLiveCommandRefs(cfg)
		// Claude's model Secret is available to Claude, but the controller
		// also reads it to select the API key and must withhold it from commands.
		if claude := r.config.Engines.ClaudeCode; claude != nil && claude.Auth.APIKeySecret != "" {
			controllerSecrets[claude.Auth.APIKeySecret] = struct{}{}
		}
		if len(spec.SecretEnv) != 0 {
			return fmt.Errorf("shadow commands require configured secret key references")
		}
	}
	if err := validateShadowContainerCredentials(spec.Env, spec.SecretKeyRefs, controllerSecrets, command.ResolveSecretRefs(commandRefs, repositorySecret), shadowRefs, isCommand); err != nil {
		return err
	}
	if err := addShadowCommandRefs(&spec.SecretKeyRefs, shadowRefs, controllerSecrets, liveSecretRefs, repositorySecret); err != nil {
		return err
	}
	for i := range spec.Sidecars {
		sidecar := &spec.Sidecars[i]
		var refs, shadowRefs map[string]engine.SecretKeyRef
		if isCommand {
			configured := r.config.Engines.Command.Sidecars
			index := slices.IndexFunc(configured, func(candidate engine.Sidecar) bool { return candidate.Name == sidecar.Name })
			if index == -1 {
				return fmt.Errorf("shadow commands require configured sidecars")
			}
			refs = configured[index].SecretKeyRefs
			shadowRefs = configured[index].ShadowSecretKeyRefs
		}
		if err := validateShadowContainerCredentials(sidecar.Env, sidecar.SecretKeyRefs, controllerSecrets, command.ResolveSecretRefs(refs, repositorySecret), shadowRefs, isCommand); err != nil {
			return fmt.Errorf("sidecar %q: %w", sidecar.Name, err)
		}
		if err := addShadowCommandRefs(&sidecar.SecretKeyRefs, shadowRefs, controllerSecrets, liveSecretRefs, repositorySecret); err != nil {
			return fmt.Errorf("sidecar %q: %w", sidecar.Name, err)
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

func validateShadowContainerCredentials(env map[string]string, refs map[string]engine.SecretKeyRef, controllerSecrets map[string]struct{}, commandRefs, shadowRefs map[string]engine.SecretKeyRef, isCommand bool) error {
	for name := range shadowRefs {
		if _, exists := commandRefs[name]; exists {
			return fmt.Errorf("environment variable %q is configured in both secret_key_refs and shadow_secret_key_refs", name)
		}
	}
	for name, value := range env {
		if shadowCredentialEnv(name) && !shadowPublicSCMOrigin(name, value) {
			return fmt.Errorf("engine requires SCM or Slack configuration, which is unavailable in shadow mode")
		}
	}
	for name, ref := range refs {
		allowed := engine.IsModelCredentialEnv(name)
		if isCommand {
			configuredRef, configured := commandRefs[name]
			allowed = configured && configuredRef == ref
		}
		if err := validateShadowSecretRef(name, ref, controllerSecrets, allowed, false); err != nil {
			return err
		}
	}
	return nil
}

func resolvedLiveCommandRefs(cfg *command.Config) map[engine.SecretKeyRef]struct{} {
	resolved := make(map[engine.SecretKeyRef]struct{})
	collect := func(refs map[string]engine.SecretKeyRef) {
		for _, ref := range refs {
			if !ref.PerRepository {
				resolved[ref] = struct{}{}
				continue
			}
			for _, secret := range cfg.RepositorySecrets {
				resolved[engine.SecretKeyRef{SecretName: secret, Key: ref.Key}] = struct{}{}
			}
		}
	}
	collect(cfg.SecretKeyRefs)
	for _, sidecar := range cfg.Sidecars {
		collect(sidecar.SecretKeyRefs)
	}
	return resolved
}

func addShadowCommandRefs(refs *map[string]engine.SecretKeyRef, configured map[string]engine.SecretKeyRef, controllerSecrets map[string]struct{}, liveSecretRefs map[engine.SecretKeyRef]struct{}, repositorySecret string) error {
	if len(configured) == 0 {
		return nil
	}
	// Only references built directly from operator configuration can add SCM credentials.
	resolved := command.ResolveSecretRefs(configured, repositorySecret)
	for name, ref := range resolved {
		if _, shared := liveSecretRefs[ref]; shared {
			return fmt.Errorf("shadow reference %q resolves to the same Secret key as a live reference", name)
		}
		if err := validateShadowSecretRef(name, ref, controllerSecrets, true, true); err != nil {
			return err
		}
	}
	maps.Copy(resolved, *refs)
	*refs = resolved
	return nil
}

func validateShadowSecretRef(name string, ref engine.SecretKeyRef, controllerSecrets map[string]struct{}, allowed, allowSCM bool) error {
	if shadowCredentialEnv(name) && (!allowSCM || !shadowSCMTokenEnv(name)) {
		return fmt.Errorf("engine requests an SCM or Slack secret reference, which is unavailable in shadow mode")
	}
	if _, blocked := controllerSecrets[ref.SecretName]; blocked || !allowed {
		return fmt.Errorf("engine requests a credential outside the model credentials allowed in shadow mode")
	}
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
	add(cfg.ReviewTasks.ContextRepoClone.TokenSecret)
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
	return shadowSCMTokenEnv(name) ||
		strings.HasPrefix(name, "GIT_ASKPASS") ||
		strings.HasPrefix(name, "OSMIA_PLUGIN_TOKEN_") ||
		strings.HasPrefix(name, "SLACK_")
}

func shadowSCMTokenEnv(name string) bool {
	name = strings.ToUpper(name)
	for _, prefix := range []string{"GH_", "GITHUB_", "GITLAB_", "GIT_TOKEN", "GLAB_"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}
