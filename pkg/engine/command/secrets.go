package command

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/unitaryai/osmia/pkg/engine"
)

// ErrNoRepositorySecret indicates that a repository-scoped ref has no matching Secret.
var ErrNoRepositorySecret = errors.New("no secret configured for the task repository")

// UsesRepositorySecrets reports whether any container needs a repository mapping.
func (c Config) UsesRepositorySecrets() bool {
	if hasRepositoryRef(c.SecretKeyRefs) {
		return true
	}
	for _, sidecar := range c.Sidecars {
		if hasRepositoryRef(sidecar.SecretKeyRefs) {
			return true
		}
	}
	return false
}

// UsesShadowRepositorySecrets reports whether any shadow-only reference needs a repository mapping.
func (c Config) UsesShadowRepositorySecrets() bool {
	return hasRepositoryRef(c.ShadowSecretKeyRefs) || slices.ContainsFunc(c.Sidecars, func(sidecar engine.Sidecar) bool {
		return hasRepositoryRef(sidecar.ShadowSecretKeyRefs)
	})
}

// RepositorySecretFor returns the configured Secret name for the repository URL.
func (c Config) RepositorySecretFor(repoURL string) (string, error) {
	_, secret, err := c.ResolveRepositorySecret(repoURL)
	return secret, err
}

// ResolveRepositorySecret returns the canonical repository URL and its configured Secret.
func (c Config) ResolveRepositorySecret(repoURL string) (string, string, error) {
	secrets, err := c.repositorySecretsByURL()
	if err != nil {
		return "", "", err
	}
	return repositorySecretFor(repoURL, secrets)
}

func hasRepositoryRef(refs map[string]engine.SecretKeyRef) bool {
	for _, ref := range refs {
		if ref.PerRepository {
			return true
		}
	}
	return false
}

func (c Config) repositorySecretsByURL() (map[string]string, error) {
	secrets := make(map[string]string, len(c.RepositorySecrets))
	for repository, secret := range c.RepositorySecrets {
		canonical, ok := canonicalRepositoryURL(repository)
		if !ok {
			return nil, fmt.Errorf("repository_secrets keys must be valid HTTPS repository URLs")
		}
		if _, exists := secrets[canonical]; exists {
			return nil, fmt.Errorf("repository_secrets contains duplicate repository URLs after normalisation")
		}
		if len(validation.IsDNS1123Subdomain(secret)) > 0 {
			return nil, fmt.Errorf("repository_secrets values must be valid kubernetes secret names")
		}
		secrets[canonical] = secret
	}
	return secrets, nil
}

func (c Config) validateRepositorySecrets() error {
	if _, err := c.repositorySecretsByURL(); err != nil {
		return err
	}
	if err := c.validateContainerSecretRefs(c.SecretKeyRefs, c.ShadowSecretKeyRefs); err != nil {
		return err
	}
	for _, sidecar := range c.Sidecars {
		if err := c.validateContainerSecretRefs(sidecar.SecretKeyRefs, sidecar.ShadowSecretKeyRefs); err != nil {
			return fmt.Errorf("sidecar %q: %w", sidecar.Name, err)
		}
	}
	return nil
}

func (c Config) validateContainerSecretRefs(live, shadow map[string]engine.SecretKeyRef) error {
	if err := c.validateSecretRefs("secret_key_refs", live); err != nil {
		return err
	}
	return c.validateSecretRefs("shadow_secret_key_refs", shadow)
}

func (c Config) validateSecretRefs(field string, refs map[string]engine.SecretKeyRef) error {
	for name, ref := range refs {
		switch {
		case ref.PerRepository && ref.SecretName != "":
			return fmt.Errorf("%s.%s must omit secret_name when per_repository is true", field, name)
		case ref.PerRepository && len(c.RepositorySecrets) == 0:
			return fmt.Errorf("%s.%s requires non-empty repository_secrets", field, name)
		case !ref.PerRepository && strings.TrimSpace(ref.SecretName) == "":
			return fmt.Errorf("%s.%s.secret_name is required", field, name)
		case strings.TrimSpace(ref.Key) == "":
			return fmt.Errorf("%s.%s.key is required", field, name)
		}
	}
	return nil
}

func repositorySecretFor(rawURL string, secrets map[string]string) (string, string, error) {
	canonical, ok := canonicalRepositoryURL(rawURL)
	if !ok {
		return "", "", fmt.Errorf("%w: invalid HTTPS repository URL", ErrNoRepositorySecret)
	}
	secret := secrets[canonical]
	if secret == "" {
		return "", "", ErrNoRepositorySecret
	}
	return canonical, secret, nil
}

// ResolveSecretRefs copies references, binding per-repository entries to the selected Secret.
func ResolveSecretRefs(refs map[string]engine.SecretKeyRef, repositorySecret string) map[string]engine.SecretKeyRef {
	resolved := maps.Clone(refs)
	for name, ref := range refs {
		if ref.PerRepository {
			resolved[name] = engine.SecretKeyRef{SecretName: repositorySecret, Key: ref.Key}
		}
	}
	return resolved
}

func canonicalRepositoryURL(raw string) (string, bool) {
	const scheme = "https://"
	if !strings.HasPrefix(raw, scheme) || strings.ContainsAny(raw, "?# ") {
		return "", false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User != nil || !validRepositoryHost(parsed) {
		return "", false
	}

	escapedPath := parsed.EscapedPath()
	repoPath := strings.TrimSuffix(strings.TrimSuffix(escapedPath, "/"), ".git")
	decodedPath, err := url.PathUnescape(repoPath)
	if err != nil || decodedPath == "" || decodedPath == "/" || path.Clean(decodedPath) != decodedPath {
		return "", false
	}
	if strings.Count(escapedPath, "/") != strings.Count(parsed.Path, "/") ||
		strings.ContainsFunc(decodedPath, func(r rune) bool { return r < 32 || r == 127 || r == '\\' }) {
		return "", false
	}

	if strings.HasSuffix(repoPath, ".git") {
		return "", false
	}
	return scheme + strings.ToLower(parsed.Host) + repoPath, true
}

func validRepositoryHost(parsed *url.URL) bool {
	host := parsed.Hostname()
	if strings.ContainsFunc(host, func(r rune) bool { return r > 127 }) || strings.HasSuffix(parsed.Host, ":") {
		return false
	}
	if port := parsed.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return false
		}
	}
	if strings.HasPrefix(parsed.Host, "[") {
		ip, err := netip.ParseAddr(host)
		return err == nil && ip.Is6() && ip.Zone() == ""
	}
	return len(validation.IsDNS1123Subdomain(strings.ToLower(strings.TrimSuffix(host, ".")))) == 0
}
