package command

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/unitaryai/osmia/pkg/engine"
)

// ErrNoRepositorySecret indicates that a repository-scoped ref has no matching Secret.
var ErrNoRepositorySecret = errors.New("no secret configured for the task repository")

func (c Config) validateRepositorySecrets() error {
	for repository, secret := range c.RepositorySecrets {
		if repository == "" || repositoryKey(repository) != repository {
			return fmt.Errorf("repository_secrets keys must be host/path with a lower-case host and without a scheme, credentials, .git suffix or trailing slash")
		}
		if len(validation.IsDNS1123Subdomain(secret)) > 0 {
			return fmt.Errorf("repository_secrets values must be valid kubernetes secret names")
		}
	}
	if err := c.validateSecretRefs(c.SecretKeyRefs); err != nil {
		return err
	}
	for _, sidecar := range c.Sidecars {
		if err := c.validateSecretRefs(sidecar.SecretKeyRefs); err != nil {
			return fmt.Errorf("sidecar %q: %w", sidecar.Name, err)
		}
	}
	return nil
}

func (c Config) validateSecretRefs(refs map[string]engine.SecretKeyRef) error {
	for name, ref := range refs {
		switch {
		case ref.PerRepository && ref.SecretName != "":
			return fmt.Errorf("secret_key_refs.%s must omit secret_name when per_repository is true", name)
		case ref.PerRepository && len(c.RepositorySecrets) == 0:
			return fmt.Errorf("secret_key_refs.%s requires non-empty repository_secrets", name)
		case !ref.PerRepository && ref.SecretName == "":
			return fmt.Errorf("secret_key_refs.%s requires secret_name", name)
		}
	}
	return nil
}

func resolveSecretRefs(refs map[string]engine.SecretKeyRef, repositorySecret string) (map[string]engine.SecretKeyRef, error) {
	resolved := maps.Clone(refs)
	for name, ref := range refs {
		if !ref.PerRepository {
			continue
		}
		if repositorySecret == "" {
			return nil, ErrNoRepositorySecret
		}
		resolved[name] = engine.SecretKeyRef{SecretName: repositorySecret, Key: ref.Key}
	}
	return resolved, nil
}

func repositoryKey(repoURL string) string {
	if !strings.Contains(repoURL, "://") && !strings.HasPrefix(repoURL, "//") {
		repoURL = "//" + repoURL
	}
	parsed, err := url.Parse(repoURL)
	if err != nil || parsed.Hostname() == "" || strings.ContainsAny(repoURL, "?#") {
		return ""
	}
	if parsed.Scheme == "" && parsed.User != nil {
		return ""
	}
	repoPath := strings.TrimSuffix(strings.TrimRight(parsed.EscapedPath(), "/"), ".git")
	if repoPath == "" || repoPath == "/" || path.Clean(repoPath) != repoPath {
		return ""
	}
	return strings.ToLower(parsed.Host) + repoPath
}
