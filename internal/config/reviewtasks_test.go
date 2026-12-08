package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// reviewTasksTestConfig returns a configuration with review tasks enabled
// that passes validation.
func reviewTasksTestConfig() *Config {
	return &Config{
		Webhook:    WebhookConfig{Enabled: true},
		GuardRails: GuardRailsConfig{AllowedRepos: []string{"https://git.example.com/acme/*"}},
		Callbacks: CallbacksConfig{
			SigningSecret: "osmia-callbacks",
			AllowedHosts:  []string{"hooks.example.com"},
		},
		ReviewTasks: ReviewTasksConfig{
			Enabled:        true,
			SigningSecret:  "osmia-review-tasks",
			AllowedEngines: []string{"claude-code", "codex"},
			AllowedModels:  []string{"example-model"},
		},
	}
}

func TestValidate_ReviewTasks(t *testing.T) {
	tests := []struct {
		name    string
		change  func(*Config)
		wantErr string
	}{
		{name: "valid"},
		{name: "disabled and empty", change: func(c *Config) { c.ReviewTasks = ReviewTasksConfig{} }},
		{name: "default engine in the allowed list", change: func(c *Config) { c.ReviewTasks.DefaultEngine = "codex" }},
		{name: "no allowed models", change: func(c *Config) { c.ReviewTasks.AllowedModels = nil }},
		{
			name:    "no signing secret",
			change:  func(c *Config) { c.ReviewTasks.SigningSecret = "" },
			wantErr: "review_tasks.signing_secret is required",
		},
		{
			name:    "secret key without a secret",
			change:  func(c *Config) { c.ReviewTasks = ReviewTasksConfig{SigningSecretKey: "hmac_key"} },
			wantErr: "review_tasks.signing_secret_key is set but review_tasks.signing_secret is not",
		},
		{
			name:    "negative replay window",
			change:  func(c *Config) { c.ReviewTasks.ReplayWindowSeconds = -1 },
			wantErr: "review_tasks.replay_window_seconds must not be negative",
		},
		{name: "allowed plugin profiles", change: func(c *Config) { c.ReviewTasks.AllowedPluginProfiles = []string{"review"} }},
		{
			name:    "blank plugin profile",
			change:  func(c *Config) { c.ReviewTasks.AllowedPluginProfiles = []string{" "} },
			wantErr: "review_tasks.allowed_plugin_profiles[0] must be a non-empty name",
		},
		{
			name:    "no allowed repositories",
			change:  func(c *Config) { c.GuardRails.AllowedRepos = nil },
			wantErr: "review_tasks.enabled requires guardrails.allowed_repos",
		},
		{
			name: "disabled without allowed repositories",
			change: func(c *Config) {
				c.ReviewTasks.Enabled = false
				c.GuardRails.AllowedRepos = nil
			},
		},
		{
			name:    "webhook server disabled",
			change:  func(c *Config) { c.Webhook.Enabled = false },
			wantErr: "review_tasks.enabled requires webhook.enabled",
		},
		{
			name:    "callbacks not configured",
			change:  func(c *Config) { c.Callbacks = CallbacksConfig{} },
			wantErr: "review_tasks.enabled requires callbacks.signing_secret and callbacks.allowed_hosts",
		},
		{
			name:    "no allowed engines",
			change:  func(c *Config) { c.ReviewTasks.AllowedEngines = nil },
			wantErr: "review_tasks.allowed_engines must not be empty",
		},
		{
			name:    "blank allowed engine",
			change:  func(c *Config) { c.ReviewTasks.AllowedEngines = []string{"claude-code", " "} },
			wantErr: "review_tasks.allowed_engines[1] must be a non-empty name",
		},
		{
			name:    "default engine not allowed",
			change:  func(c *Config) { c.ReviewTasks.DefaultEngine = "aider" },
			wantErr: `review_tasks.default_engine "aider" is not in review_tasks.allowed_engines`,
		},
		{name: "allowed context repositories", change: func(c *Config) {
			c.ReviewTasks.AllowedContextRepos = []string{"https://git.example.com/acme/*"}
			c.ReviewTasks.ContextRepoClone = ContextRepoCloneConfig{TokenSecret: "context-clone", TokenSecretKey: "pat", TokenHost: "git.example.com"}
		}},
		{name: "context clone token host with a port", change: func(c *Config) {
			c.ReviewTasks.ContextRepoClone = ContextRepoCloneConfig{TokenSecret: "context-clone", TokenHost: "git.example.com:8443"}
		}},
		{
			name: "context clone token without a host",
			change: func(c *Config) {
				c.ReviewTasks.ContextRepoClone = ContextRepoCloneConfig{TokenSecret: "context-clone"}
			},
			wantErr: "review_tasks.context_repo_clone.token_host is required when review_tasks.context_repo_clone.token_secret is set",
		},
		{
			name: "context clone token host without a token",
			change: func(c *Config) {
				c.ReviewTasks.ContextRepoClone = ContextRepoCloneConfig{TokenHost: "git.example.com"}
			},
			wantErr: "review_tasks.context_repo_clone.token_host is set but review_tasks.context_repo_clone.token_secret is not",
		},
		{
			name:    "blank allowed context repository",
			change:  func(c *Config) { c.ReviewTasks.AllowedContextRepos = []string{""} },
			wantErr: "review_tasks.allowed_context_repos[0] must be a non-empty name",
		},
		{
			name: "context clone token key without a secret",
			change: func(c *Config) {
				c.ReviewTasks = ReviewTasksConfig{ContextRepoClone: ContextRepoCloneConfig{TokenSecretKey: "pat"}}
			},
			wantErr: "review_tasks.context_repo_clone.token_secret_key is set but review_tasks.context_repo_clone.token_secret is not",
		},
		{
			name: "context clone token host with a scheme",
			change: func(c *Config) {
				c.ReviewTasks.ContextRepoClone = ContextRepoCloneConfig{TokenSecret: "context-clone", TokenHost: "https://git.example.com"}
			},
			wantErr: `review_tasks.context_repo_clone.token_host must be a host name, optionally with a port, got "https://git.example.com"`,
		},
		{
			name: "context clone token host with a path",
			change: func(c *Config) {
				c.ReviewTasks.ContextRepoClone = ContextRepoCloneConfig{TokenSecret: "context-clone", TokenHost: "git.example.com/acme"}
			},
			wantErr: "review_tasks.context_repo_clone.token_host must be a host name",
		},
		{
			name: "context clone token host with a wildcard",
			change: func(c *Config) {
				c.ReviewTasks.ContextRepoClone = ContextRepoCloneConfig{TokenSecret: "context-clone", TokenHost: "*.example.com"}
			},
			wantErr: "review_tasks.context_repo_clone.token_host must be a host name",
		},
		{
			name:    "padded context clone username",
			change:  func(c *Config) { c.ReviewTasks.ContextRepoClone.Username = " bot" },
			wantErr: "review_tasks.context_repo_clone.username must not have surrounding whitespace",
		},
		{
			name:    "padded allowed model",
			change:  func(c *Config) { c.ReviewTasks.AllowedModels = []string{"example-model "} },
			wantErr: "review_tasks.allowed_models[0] must be a non-empty name",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := reviewTasksTestConfig()
			if tt.change != nil {
				tt.change(cfg)
			}

			err := cfg.Validate()

			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestValidate_ReviewTasksOnBedrock(t *testing.T) {
	bedrock := func() *ClaudeCodeEngineConfig {
		return &ClaudeCodeEngineConfig{
			Auth: AuthConfig{Method: AuthMethodBedrock, BedrockRegion: "eu-west-2"},
			Models: ClaudeCodeModels{
				Main: "example-main", Opus: "example-opus", Sonnet: "example-sonnet", Haiku: "example-haiku",
			},
		}
	}
	tests := []struct {
		name    string
		change  func(*Config)
		wantErr string
	}{
		{
			name: "pinned model and claude-code only",
			change: func(c *Config) {
				c.ReviewTasks.AllowedEngines = []string{"claude-code"}
				c.ReviewTasks.AllowedModels = []string{"example-sonnet"}
			},
		},
		{
			name: "model outside the pinned models",
			change: func(c *Config) {
				c.ReviewTasks.AllowedEngines = []string{"claude-code"}
			},
			wantErr: `review_tasks.allowed_models[0] "example-model" must be one of engines.claude-code.models`,
		},
		{
			name: "another engine",
			change: func(c *Config) {
				c.ReviewTasks.AllowedModels = nil
			},
			wantErr: "review_tasks.allowed_engines[1] lets an engine other than",
		},
		{
			name: "disabled with other engines and models",
			change: func(c *Config) {
				c.ReviewTasks.Enabled = false
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := reviewTasksTestConfig()
			cfg.Engines.ClaudeCode = bedrock()
			tt.change(cfg)

			err := cfg.Validate()

			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestReviewTasksConfigDefaults(t *testing.T) {
	cfg := ReviewTasksConfig{AllowedEngines: []string{"codex", "claude-code"}}

	assert.Equal(t, "codex", cfg.EffectiveDefaultEngine())
	assert.Equal(t, DefaultReviewTasksReplayWindowSeconds, cfg.EffectiveReplayWindowSeconds())

	cfg.DefaultEngine = "claude-code"
	cfg.ReplayWindowSeconds = 60

	assert.Equal(t, "claude-code", cfg.EffectiveDefaultEngine())
	assert.Equal(t, 60, cfg.EffectiveReplayWindowSeconds())
}

func TestContextRepoCloneConfigDefaults(t *testing.T) {
	cfg := ContextRepoCloneConfig{}

	assert.Equal(t, DefaultContextRepoCloneTokenSecretKey, cfg.EffectiveTokenSecretKey())
	assert.Equal(t, DefaultContextRepoCloneUsername, cfg.EffectiveUsername())

	cfg.TokenSecretKey = "pat"
	cfg.Username = "oauth2"

	assert.Equal(t, "pat", cfg.EffectiveTokenSecretKey())
	assert.Equal(t, "oauth2", cfg.EffectiveUsername())
}

func TestLoad_ReviewTasks(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "osmia-config.yaml")
	require.NoError(t, os.WriteFile(tmp, []byte(`
webhook:
  enabled: true
guardrails:
  allowed_repos: ["https://git.example.com/acme/*"]
callbacks:
  signing_secret: osmia-callbacks
  allowed_hosts: [hooks.example.com]
review_tasks:
  enabled: true
  signing_secret: osmia-review-tasks
  signing_secret_key: hmac_key
  replay_window_seconds: 120
  allowed_engines: [claude-code]
  default_engine: claude-code
  allowed_models: [example-model]
  allowed_plugin_profiles: [review]
  allowed_context_repos: ["https://git.example.com/acme/lib"]
  context_repo_clone:
    image: git.example.com/tools/git:1
    token_secret: context-clone
    token_secret_key: pat
    token_host: git.example.com
    username: oauth2
`), 0o600))

	got, err := Load(tmp)

	require.NoError(t, err)
	assert.Equal(t, ReviewTasksConfig{
		Enabled:               true,
		SigningSecret:         "osmia-review-tasks",
		SigningSecretKey:      "hmac_key",
		ReplayWindowSeconds:   120,
		AllowedEngines:        []string{"claude-code"},
		DefaultEngine:         "claude-code",
		AllowedModels:         []string{"example-model"},
		AllowedPluginProfiles: []string{"review"},
		AllowedContextRepos:   []string{"https://git.example.com/acme/lib"},
		ContextRepoClone: ContextRepoCloneConfig{
			Image:          "git.example.com/tools/git:1",
			TokenSecret:    "context-clone",
			TokenSecretKey: "pat",
			TokenHost:      "git.example.com",
			Username:       "oauth2",
		},
	}, got.ReviewTasks)
}
