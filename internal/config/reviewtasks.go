package config

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// DefaultReviewTasksReplayWindowSeconds is how far, in either direction, a
// review task's signed timestamp may be from the controller's clock when
// review_tasks.replay_window_seconds is not set.
const DefaultReviewTasksReplayWindowSeconds = 300

// DefaultContextRepoCloneTokenSecretKey is the key within
// review_tasks.context_repo_clone.token_secret that holds the clone token
// when token_secret_key is not set.
const DefaultContextRepoCloneTokenSecretKey = "token"

// DefaultWorkspaceScanImage is the image that checks a read_only task's
// repository out and scans its workspace when
// review_tasks.workspace_scan.image is not set: the official gitleaks
// image, which also has a shell and git.
const DefaultWorkspaceScanImage = "ghcr.io/gitleaks/gitleaks:v8.30.0"

// DefaultContextRepoCloneUsername is the user name sent with the clone token
// when review_tasks.context_repo_clone.username is not set. GitHub expects it
// with an app installation token, and GitHub and GitLab accept any user name
// with a personal or project access token.
const DefaultContextRepoCloneUsername = "x-access-token"

// ReviewTasksConfig configures the review task endpoint: an authenticated
// HTTP endpoint on the webhook server through which an external system asks
// for a read-only review of a repository at a given ref and has the result
// sent to a callback URL. No ticketing backend is involved. Requests are
// signed with HMAC-SHA256, like outgoing callbacks, using a key read from a
// Kubernetes Secret at start-up. See docs/api/review-tasks.md.
type ReviewTasksConfig struct {
	// Enabled registers the endpoint. When false the endpoint does not
	// exist and answers 404.
	Enabled bool `yaml:"enabled"`
	// SigningSecret names the Kubernetes Secret, in the controller's
	// namespace, holding the HMAC key requests are signed with. Required
	// when Enabled.
	SigningSecret string `yaml:"signing_secret,omitempty"`
	// SigningSecretKey is the key within SigningSecret. Default:
	// "signing_secret".
	SigningSecretKey string `yaml:"signing_secret_key,omitempty"`
	// ReplayWindowSeconds is how far, in either direction, a request's
	// signed timestamp may be from the controller's clock. Default: 300.
	ReplayWindowSeconds int `yaml:"replay_window_seconds,omitempty"`
	// AllowedEngines are the engines a review task may ask for. Required
	// when Enabled.
	AllowedEngines []string `yaml:"allowed_engines,omitempty"`
	// DefaultEngine is the engine used when a review task names none.
	// Default: the first entry of AllowedEngines.
	DefaultEngine string `yaml:"default_engine,omitempty"`
	// AllowedModels are the models a review task may ask for. When empty, a
	// review task may not choose a model and runs on the engine's default.
	AllowedModels []string `yaml:"allowed_models,omitempty"`
	// AllowedPluginProfiles are the Claude Code plugin profiles a review
	// task may choose with an "osmia-plugins:<profile>" label. A profile
	// can change the engine image, run an init script and mount plugin
	// read tokens, so when empty a review task may not choose one and runs
	// with the default plugins only.
	AllowedPluginProfiles []string `yaml:"allowed_plugin_profiles,omitempty"`
	// AllowedContextRepos are the repositories a review task may ask to
	// have mounted read-only next to the one under review, as patterns in
	// the syntax of guardrails.allowed_repos. When empty, a review task may
	// not ask for any.
	AllowedContextRepos []string `yaml:"allowed_context_repos,omitempty"`
	// ContextRepoClone configures the init containers that fetch context
	// repositories.
	ContextRepoClone ContextRepoCloneConfig `yaml:"context_repo_clone,omitempty"`
	// WorkspaceScan configures the init containers that check a review
	// task's repository out and scan it, with its context repositories,
	// before the agent starts.
	WorkspaceScan WorkspaceScanConfig `yaml:"workspace_scan,omitempty"`
}

// WorkspaceScanConfig configures the checkout and scan of a read_only
// task's workspace. The scan withholds files that hold secrets from the
// agent and flags text aimed at the reviewer.
type WorkspaceScanConfig struct {
	// Image is the image the checkout and scan init containers run. It
	// needs a shell with awk, find and xargs, git 2.30 or later, and gitleaks
	// 8.30 or a later 8.x release. Default: the official gitleaks image
	// osmia was tested with.
	Image string `yaml:"image,omitempty"`
}

// EffectiveImage returns Image, or its default when unset.
func (c WorkspaceScanConfig) EffectiveImage() string {
	if c.Image != "" {
		return c.Image
	}
	return DefaultWorkspaceScanImage
}

// ContextRepoCloneConfig configures how context repositories are fetched.
// Each is fetched by an init container before the agent starts; the token,
// if any, is given to the init containers only, never to the agent.
type ContextRepoCloneConfig struct {
	// Image is the image the init containers run. It needs a shell and
	// git 2.25 or later. Default: the agent's own image.
	Image string `yaml:"image,omitempty"`
	// TokenSecret names the Kubernetes Secret, in the agent's namespace,
	// holding a token with read access to the context repositories. When
	// empty they are fetched without credentials.
	TokenSecret string `yaml:"token_secret,omitempty"`
	// TokenSecretKey is the key within TokenSecret. Default: "token".
	TokenSecretKey string `yaml:"token_secret_key,omitempty"`
	// TokenHost is the host, with its port if it has one, the token is
	// for. Git is given the token only for that host, so a context
	// repository elsewhere, or a redirect to another host, never gets it.
	// Required when TokenSecret is set.
	TokenHost string `yaml:"token_host,omitempty"`
	// Username is the user name sent with the token. Default:
	// "x-access-token".
	Username string `yaml:"username,omitempty"`
}

// EffectiveTokenSecretKey returns TokenSecretKey, or its default when unset.
func (c ContextRepoCloneConfig) EffectiveTokenSecretKey() string {
	if c.TokenSecretKey != "" {
		return c.TokenSecretKey
	}
	return DefaultContextRepoCloneTokenSecretKey
}

// EffectiveUsername returns Username, or its default when unset.
func (c ContextRepoCloneConfig) EffectiveUsername() string {
	if c.Username != "" {
		return c.Username
	}
	return DefaultContextRepoCloneUsername
}

// EffectiveDefaultEngine returns the engine a review task runs on when it
// names none: DefaultEngine, or the first allowed engine.
func (c ReviewTasksConfig) EffectiveDefaultEngine() string {
	if c.DefaultEngine != "" {
		return c.DefaultEngine
	}
	if len(c.AllowedEngines) > 0 {
		return c.AllowedEngines[0]
	}
	return ""
}

// EffectiveReplayWindowSeconds returns ReplayWindowSeconds, or its default
// when unset.
func (c ReviewTasksConfig) EffectiveReplayWindowSeconds() int {
	if c.ReplayWindowSeconds > 0 {
		return c.ReplayWindowSeconds
	}
	return DefaultReviewTasksReplayWindowSeconds
}

// validateReviewTasks refuses review task settings that could never accept a
// task, or could accept one whose result could never be sent back. A review
// task always carries a callback URL, so callbacks must be configured, and
// the endpoint lives on the webhook server, so that must be enabled. A
// review run gets the deployment's SCM credentials and runs a prompt its
// submitter wrote, so guardrails.allowed_repos must limit which
// repositories it may be pointed at.
func validateReviewTasks(c *Config) error {
	rt := c.ReviewTasks
	if rt.ReplayWindowSeconds < 0 {
		return fmt.Errorf("review_tasks.replay_window_seconds must not be negative, got %d", rt.ReplayWindowSeconds)
	}
	if rt.SigningSecretKey != "" && rt.SigningSecret == "" {
		return fmt.Errorf("review_tasks.signing_secret_key is set but review_tasks.signing_secret is not")
	}
	if err := validateContextRepoClone(rt.ContextRepoClone); err != nil {
		return err
	}
	if !rt.Enabled {
		return nil
	}
	if rt.SigningSecret == "" {
		return fmt.Errorf("review_tasks.signing_secret is required when review_tasks.enabled is true")
	}
	if !c.Webhook.Enabled {
		return fmt.Errorf("review_tasks.enabled requires webhook.enabled, since the endpoint is served by the webhook server")
	}
	if c.Callbacks.SigningSecret == "" || len(c.Callbacks.AllowedHosts) == 0 {
		return fmt.Errorf("review_tasks.enabled requires callbacks.signing_secret and callbacks.allowed_hosts, since every review task sends its result to a callback URL")
	}
	if len(c.GuardRails.AllowedRepos) == 0 {
		return fmt.Errorf("review_tasks.enabled requires guardrails.allowed_repos, since a review run gets the deployment's SCM credentials and an empty list allows every repository")
	}
	if err := validateReviewTaskNames("review_tasks.allowed_engines", rt.AllowedEngines); err != nil {
		return err
	}
	if len(rt.AllowedEngines) == 0 {
		return fmt.Errorf("review_tasks.allowed_engines must not be empty when review_tasks.enabled is true")
	}
	if rt.DefaultEngine != "" && !slices.Contains(rt.AllowedEngines, rt.DefaultEngine) {
		return fmt.Errorf("review_tasks.default_engine %q is not in review_tasks.allowed_engines", rt.DefaultEngine)
	}
	if err := validateReviewTaskNames("review_tasks.allowed_models", rt.AllowedModels); err != nil {
		return err
	}
	if err := validateReviewTaskNames("review_tasks.allowed_context_repos", rt.AllowedContextRepos); err != nil {
		return err
	}
	return validateReviewTaskNames("review_tasks.allowed_plugin_profiles", rt.AllowedPluginProfiles)
}

// contextTokenHostPattern is a host name with an optional port: what git
// matches a credential.<url> setting against.
var contextTokenHostPattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?$`)

// validateContextRepoClone refuses a token key or host without a Secret to
// read the token from, a token without the one host it may be sent to, and
// a user name no server would match.
func validateContextRepoClone(c ContextRepoCloneConfig) error {
	if c.TokenSecretKey != "" && c.TokenSecret == "" {
		return fmt.Errorf("review_tasks.context_repo_clone.token_secret_key is set but review_tasks.context_repo_clone.token_secret is not")
	}
	if c.TokenHost != "" && c.TokenSecret == "" {
		return fmt.Errorf("review_tasks.context_repo_clone.token_host is set but review_tasks.context_repo_clone.token_secret is not")
	}
	if c.TokenSecret != "" && c.TokenHost == "" {
		return fmt.Errorf("review_tasks.context_repo_clone.token_host is required when review_tasks.context_repo_clone.token_secret is set, so the token is only ever sent to that host")
	}
	if c.TokenHost != "" && !contextTokenHostPattern.MatchString(c.TokenHost) {
		return fmt.Errorf("review_tasks.context_repo_clone.token_host must be a host name, optionally with a port, got %q", c.TokenHost)
	}
	if strings.TrimSpace(c.Username) != c.Username {
		return fmt.Errorf("review_tasks.context_repo_clone.username must not have surrounding whitespace")
	}
	return nil
}

// validateReviewTaskNames refuses blank or padded entries, which no request
// could ever match.
func validateReviewTaskNames(field string, names []string) error {
	for i, name := range names {
		if name == "" || strings.TrimSpace(name) != name {
			return fmt.Errorf("%s[%d] must be a non-empty name without surrounding whitespace, got %q", field, i, name)
		}
	}
	return nil
}

// validateReviewTasksBedrock keeps review tasks inside the Bedrock region:
// every model a review task may ask for must be one of the pinned models.
// The engines it may ask for are checked by validateOnlyClaudeCodeEngine.
func validateReviewTasksBedrock(c *Config) error {
	cc := c.Engines.ClaudeCode
	pinned := []string{cc.Models.Main, cc.Models.Opus, cc.Models.Sonnet, cc.Models.Haiku}
	for i, model := range c.ReviewTasks.AllowedModels {
		if !slices.Contains(pinned, model) {
			return fmt.Errorf("review_tasks.allowed_models[%d] %q must be one of engines.claude-code.models when engines.claude-code.auth.method is %q", i, model, AuthMethodBedrock)
		}
	}
	return nil
}
