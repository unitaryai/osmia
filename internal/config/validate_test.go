package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/pkg/engine"
)

// TestValidate_PodAnnotations pins that a malformed agent pod annotation is
// rejected at startup, rather than surfacing as every agent Job failing.
func TestValidate_PodAnnotations(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		wantErr     bool
	}{
		{name: "none configured", annotations: nil},
		{name: "valid prefixed key", annotations: map[string]string{"karpenter.sh/do-not-disrupt": "true"}},
		{name: "invalid key", annotations: map[string]string{"not a valid key!": "true"}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{Execution: ExecutionConfig{PodAnnotations: tt.annotations}}

			err := cfg.Validate()

			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "execution.pod_annotations")
				return
			}
			assert.NoError(t, err)
		})
	}
}

// TestValidate_EngineResources pins that a malformed quantity, or a request
// above its limit, is rejected at startup. The job builders panic on the first
// and Kubernetes refuses the pod for the second.
func TestValidate_EngineResources(t *testing.T) {
	bad := engine.Resources{Memory: "4 gigs"}
	claudeCode := func(requests, limits engine.Resources) EnginesConfig {
		return EnginesConfig{ClaudeCode: &ClaudeCodeEngineConfig{ResourceRequests: requests, ResourceLimits: limits}}
	}
	tests := []struct {
		name    string
		engines EnginesConfig
		wantErr string
	}{
		{name: "valid", engines: EnginesConfig{ClaudeCode: &ClaudeCodeEngineConfig{ResourceLimits: engine.Resources{CPU: "2", Memory: "4Gi"}}}},
		{name: "claude-code", engines: EnginesConfig{ClaudeCode: &ClaudeCodeEngineConfig{ResourceLimits: bad}}, wantErr: "engines.claude-code.resource_limits.memory"},
		{name: "codex", engines: EnginesConfig{Codex: &CodexEngineConfig{ResourceRequests: bad}}, wantErr: "engines.codex.resource_requests.memory"},
		{name: "aider", engines: EnginesConfig{Aider: &AiderEngineConfig{ResourceLimits: bad}}, wantErr: "engines.aider.resource_limits.memory"},
		{name: "opencode", engines: EnginesConfig{OpenCode: &OpenCodeEngineConfig{ResourceLimits: bad}}, wantErr: "engines.opencode.resource_limits.memory"},
		{name: "cline negative", engines: EnginesConfig{Cline: &ClineEngineConfig{ResourceRequests: engine.Resources{CPU: "-1"}}}, wantErr: "engines.cline.resource_requests.cpu"},
		{name: "request only", engines: claudeCode(engine.Resources{CPU: "4", Memory: "8Gi"}, engine.Resources{})},
		{name: "request equal to limit", engines: claudeCode(engine.Resources{CPU: "1000m", Memory: "1Gi"}, engine.Resources{CPU: "1", Memory: "1024Mi"})},
		{name: "cpu request above limit", engines: claudeCode(engine.Resources{CPU: "1500m"}, engine.Resources{CPU: "1"}), wantErr: "engines.claude-code.resource_requests.cpu"},
		{name: "memory request above limit", engines: claudeCode(engine.Resources{Memory: "4Gi"}, engine.Resources{Memory: "2Gi"}), wantErr: "engines.claude-code.resource_requests.memory"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{Engines: tt.engines}

			err := cfg.Validate()

			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			assert.NoError(t, err)
		})
	}
}

// TestValidate_NodeSelector pins that a malformed agent node selector is
// rejected at startup, rather than surfacing as every agent Job failing.
func TestValidate_NodeSelector(t *testing.T) {
	tests := []struct {
		name     string
		selector map[string]string
		wantErr  bool
	}{
		{name: "none configured", selector: nil},
		{name: "valid zone label", selector: map[string]string{"topology.kubernetes.io/zone": "eu-west-1b"}},
		{name: "invalid key", selector: map[string]string{"not a valid key!": "eu-west-1b"}, wantErr: true},
		{name: "invalid value", selector: map[string]string{"topology.kubernetes.io/zone": "not a valid value!"}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{Execution: ExecutionConfig{NodeSelector: tt.selector}}

			err := cfg.Validate()

			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "execution.node_selector")
				return
			}
			assert.NoError(t, err)
		})
	}
}

// TestValidate_ShortcutLabels checks webhook compatibility and rejects blank labels.
func TestValidate_ShortcutLabels(t *testing.T) {
	labels := map[string]any{"labels": []any{"team-a"}}
	shortcutWebhook := WebhookConfig{Shortcut: &WebhookSourceConfig{Secret: "example-secret"}}

	tests := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{
			name: "labels with shortcut webhook",
			cfg: Config{
				Ticketing: TicketingConfig{Backend: "shortcut", Config: labels},
				Webhook:   shortcutWebhook,
			},
		},
		{
			name: "labels without webhook",
			cfg:  Config{Ticketing: TicketingConfig{Backend: "shortcut", Config: labels}},
		},
		{
			name: "shortcut webhook without labels",
			cfg: Config{
				Ticketing: TicketingConfig{Backend: "shortcut", Config: map[string]any{}},
				Webhook:   shortcutWebhook,
			},
		},
		{
			name: "other backend with labels and shortcut webhook",
			cfg: Config{
				Ticketing: TicketingConfig{Backend: "github", Config: labels},
				Webhook:   shortcutWebhook,
			},
		},
		{
			name:    "blank among labels",
			cfg:     Config{Ticketing: TicketingConfig{Backend: "shortcut", Config: map[string]any{"labels": []any{"team-a", ""}}}},
			wantErr: true,
		},
		{
			name:    "whitespace-only label",
			cfg:     Config{Ticketing: TicketingConfig{Backend: "shortcut", Config: map[string]any{"labels": []any{"  "}}}},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg

			err := cfg.Validate()

			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "ticketing.config.labels")
				return
			}
			assert.NoError(t, err)
		})
	}
}

// TestValidate_ClaudeCodeBedrock pins that Bedrock is refused at startup
// unless it names a region and every model, and has no API key.
func TestValidate_ClaudeCodeBedrock(t *testing.T) {
	models := ClaudeCodeModels{
		Main:   "example-main-model",
		Opus:   "example-opus-model",
		Sonnet: "example-sonnet-model",
		Haiku:  "example-haiku-model",
	}
	bedrock := AuthConfig{Method: "bedrock", BedrockRegion: "example-region-1"}

	tests := []struct {
		name       string
		engine     ClaudeCodeEngineConfig
		wantField  string
		wantPhrase string
	}{
		{name: "valid", engine: ClaudeCodeEngineConfig{Auth: bedrock, Models: models}},
		{
			name:      "no region",
			engine:    ClaudeCodeEngineConfig{Auth: AuthConfig{Method: "bedrock"}, Models: models},
			wantField: "engines.claude-code.auth.bedrock_region",
		},
		{
			name:      "no main model",
			engine:    ClaudeCodeEngineConfig{Auth: bedrock, Models: ClaudeCodeModels{Opus: "o", Sonnet: "s", Haiku: "h"}},
			wantField: "engines.claude-code.models.main",
		},
		{
			name:      "no opus model",
			engine:    ClaudeCodeEngineConfig{Auth: bedrock, Models: ClaudeCodeModels{Main: "m", Sonnet: "s", Haiku: "h"}},
			wantField: "engines.claude-code.models.opus",
		},
		{
			name:      "no sonnet model",
			engine:    ClaudeCodeEngineConfig{Auth: bedrock, Models: ClaudeCodeModels{Main: "m", Opus: "o", Haiku: "h"}},
			wantField: "engines.claude-code.models.sonnet",
		},
		{
			name:      "no haiku model",
			engine:    ClaudeCodeEngineConfig{Auth: bedrock, Models: ClaudeCodeModels{Main: "m", Opus: "o", Sonnet: "s"}},
			wantField: "engines.claude-code.models.haiku",
		},
		{
			name: "api key secret alongside",
			engine: ClaudeCodeEngineConfig{
				Auth:   AuthConfig{Method: "bedrock", BedrockRegion: "example-region-1", APIKeySecret: "anthropic"},
				Models: models,
			},
			wantField: "engines.claude-code.auth.api_key_secret",
		},
		{
			name: "api key key alongside",
			engine: ClaudeCodeEngineConfig{
				Auth:   AuthConfig{Method: "bedrock", BedrockRegion: "example-region-1", APIKeyKey: "api_key"},
				Models: models,
			},
			wantField: "engines.claude-code.auth.api_key_key",
		},
		{
			name:   "fallback model is one of the pinned models",
			engine: ClaudeCodeEngineConfig{Auth: bedrock, Models: models, FallbackModel: " example-haiku-model "},
		},
		{
			name:      "fallback model is not one of the pinned models",
			engine:    ClaudeCodeEngineConfig{Auth: bedrock, Models: models, FallbackModel: "example-other-model"},
			wantField: "engines.claude-code.fallback_model",
		},
		{
			name:      "fallback model is an alias",
			engine:    ClaudeCodeEngineConfig{Auth: bedrock, Models: models, FallbackModel: "haiku"},
			wantField: "engines.claude-code.fallback_model",
		},
		{
			name:   "api key method needs no models",
			engine: ClaudeCodeEngineConfig{Auth: AuthConfig{Method: "api_key", APIKeySecret: "anthropic"}},
		},
		{
			name:   "api key method takes any fallback model",
			engine: ClaudeCodeEngineConfig{Auth: AuthConfig{Method: "api_key", APIKeySecret: "anthropic"}, FallbackModel: "example-other-model"},
		},
		{
			name:       "allow other engines without bedrock",
			engine:     ClaudeCodeEngineConfig{Auth: AuthConfig{Method: "api_key", APIKeySecret: "anthropic"}, AllowOtherEngines: true},
			wantField:  "engines.claude-code.allow_other_engines",
			wantPhrase: "is only used when",
		},
		{
			name:       "models without bedrock",
			engine:     ClaudeCodeEngineConfig{Auth: AuthConfig{Method: "api_key", APIKeySecret: "anthropic"}, Models: models},
			wantField:  "engines.claude-code.models",
			wantPhrase: "is only used when",
		},
		{
			name:       "capitalised method",
			engine:     ClaudeCodeEngineConfig{Auth: AuthConfig{Method: "Bedrock", BedrockRegion: "example-region-1"}, Models: models},
			wantField:  "engines.claude-code.auth.method",
			wantPhrase: "must be written exactly",
		},
		{
			name:       "method with surrounding whitespace",
			engine:     ClaudeCodeEngineConfig{Auth: AuthConfig{Method: " bedrock", BedrockRegion: "example-region-1"}, Models: models},
			wantField:  "engines.claude-code.auth.method",
			wantPhrase: "must be written exactly",
		},
		{
			name:      "whitespace-only region",
			engine:    ClaudeCodeEngineConfig{Auth: AuthConfig{Method: "bedrock", BedrockRegion: "  "}, Models: models},
			wantField: "engines.claude-code.auth.bedrock_region",
		},
		{
			name:      "whitespace-only model",
			engine:    ClaudeCodeEngineConfig{Auth: bedrock, Models: ClaudeCodeModels{Main: " ", Opus: "o", Sonnet: "s", Haiku: "h"}},
			wantField: "engines.claude-code.models.main",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			engine := tt.engine
			cfg := &Config{Engines: EnginesConfig{ClaudeCode: &engine}}

			err := cfg.Validate()

			if tt.wantField != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantField)
				assert.Contains(t, err.Error(), tt.wantPhrase)
				return
			}
			assert.NoError(t, err)
		})
	}
}

// TestValidate_ClaudeCodeBedrockTrimsValues pins that the region and models
// are trimmed in place, so the values that passed validation are the ones
// the agent is given.
func TestValidate_ClaudeCodeBedrockTrimsValues(t *testing.T) {
	cfg := &Config{Engines: EnginesConfig{ClaudeCode: &ClaudeCodeEngineConfig{
		Auth: AuthConfig{Method: "bedrock", BedrockRegion: " example-region-1\t"},
		Models: ClaudeCodeModels{
			Main:   " example-main-model",
			Opus:   "example-opus-model ",
			Sonnet: "\texample-sonnet-model\n",
			Haiku:  "  example-haiku-model  ",
		},
	}}}

	err := cfg.Validate()

	require.NoError(t, err)
	assert.Equal(t, "example-region-1", cfg.Engines.ClaudeCode.Auth.BedrockRegion)
	assert.Equal(t, ClaudeCodeModels{
		Main:   "example-main-model",
		Opus:   "example-opus-model",
		Sonnet: "example-sonnet-model",
		Haiku:  "example-haiku-model",
	}, cfg.Engines.ClaudeCode.Models)
}

// TestValidate_ClaudeCodeBedrockOtherEngines pins that, with the bedrock
// method, no configuration lets an engine other than Claude Code be given a
// task, unless allow_other_engines says so.
func TestValidate_ClaudeCodeBedrockOtherEngines(t *testing.T) {
	bedrockEngine := func(allowOtherEngines bool) *ClaudeCodeEngineConfig {
		return &ClaudeCodeEngineConfig{
			Auth: AuthConfig{Method: "bedrock", BedrockRegion: "example-region-1"},
			Models: ClaudeCodeModels{
				Main:   "example-main-model",
				Opus:   "example-opus-model",
				Sonnet: "example-sonnet-model",
				Haiku:  "example-haiku-model",
			},
			AllowOtherEngines: allowOtherEngines,
		}
	}
	tournament := func(judge string) CompetitiveExecutionConfig {
		return CompetitiveExecutionConfig{Enabled: true, DefaultCandidates: 2, JudgeEngine: judge}
	}

	tests := []struct {
		name      string
		cfg       Config
		wantField string
	}{
		{
			name: "claude-code everywhere",
			cfg: Config{
				Engines: EnginesConfig{
					Default:         "claude-code",
					FallbackEngines: []string{"claude-code"},
					ClaudeCode:      bedrockEngine(false),
				},
				CompetitiveExecution: tournament("claude-code"),
				IncidentTriage:       IncidentTriageConfig{Engine: "claude-code"},
			},
		},
		{
			name: "default engine",
			cfg: Config{Engines: EnginesConfig{
				Default:    "codex",
				ClaudeCode: bedrockEngine(false),
			}},
			wantField: "engines.default",
		},
		{
			name: "fallback engine",
			cfg: Config{Engines: EnginesConfig{
				Default:         "claude-code",
				FallbackEngines: []string{"claude-code", "aider"},
				ClaudeCode:      bedrockEngine(false),
			}},
			wantField: "engines.fallback_engines[1]",
		},
		{
			name: "tournament judge",
			cfg: Config{
				Engines:              EnginesConfig{ClaudeCode: bedrockEngine(false)},
				CompetitiveExecution: tournament("codex"),
			},
			wantField: "competitive_execution.judge_engine",
		},
		{
			name: "incident triage engine",
			cfg: Config{
				Engines:        EnginesConfig{ClaudeCode: bedrockEngine(false)},
				IncidentTriage: IncidentTriageConfig{Engine: "opencode"},
			},
			wantField: "incident_triage.engine",
		},
		{
			name: "aider configured",
			cfg: Config{Engines: EnginesConfig{
				ClaudeCode: bedrockEngine(false),
				Aider:      &AiderEngineConfig{},
			}},
			wantField: "engines.aider",
		},
		{
			name: "cline configured",
			cfg: Config{Engines: EnginesConfig{
				ClaudeCode: bedrockEngine(false),
				Cline:      &ClineEngineConfig{},
			}},
			wantField: "engines.cline",
		},
		{
			name: "codex configured as a tournament candidate",
			cfg: Config{
				Engines: EnginesConfig{
					ClaudeCode: bedrockEngine(false),
					Codex:      &CodexEngineConfig{},
				},
				CompetitiveExecution: tournament(""),
			},
			wantField: "engines.codex",
		},
		{
			name: "opencode configured",
			cfg: Config{Engines: EnginesConfig{
				ClaudeCode: bedrockEngine(false),
				OpenCode:   &OpenCodeEngineConfig{},
			}},
			wantField: "engines.opencode",
		},
		{
			name: "allow other engines",
			cfg: Config{
				Engines: EnginesConfig{
					Default:         "codex",
					FallbackEngines: []string{"aider"},
					ClaudeCode:      bedrockEngine(true),
					Aider:           &AiderEngineConfig{},
					Codex:           &CodexEngineConfig{},
				},
				CompetitiveExecution: tournament("claude-code"),
			},
		},
		{
			name: "mixed engines without bedrock",
			cfg: Config{
				Engines: EnginesConfig{
					Default:         "codex",
					FallbackEngines: []string{"aider", "claude-code"},
					ClaudeCode:      &ClaudeCodeEngineConfig{Auth: AuthConfig{Method: "api_key", APIKeySecret: "anthropic"}},
					Aider:           &AiderEngineConfig{},
					Codex:           &CodexEngineConfig{},
				},
				CompetitiveExecution: tournament("claude-code"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg

			err := cfg.Validate()

			if tt.wantField != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantField)
				assert.Contains(t, err.Error(), "engines.claude-code.allow_other_engines")
				return
			}
			assert.NoError(t, err)
		})
	}
}

// TestValidate_Callbacks pins that callback limits cannot be negative, that
// an allowed host written as a URL or with a port is refused at startup (it
// would never match a callback URL's host), and that a signing secret and
// allowed hosts are set together or not at all: with only one, every callback
// would be refused.
func TestValidate_Callbacks(t *testing.T) {
	tests := []struct {
		name      string
		callbacks CallbacksConfig
		wantErr   string
	}{
		{name: "not configured"},
		{
			name: "fully configured",
			callbacks: CallbacksConfig{
				SigningSecret:         "osmia-callbacks",
				SigningSecretKey:      "hmac_key",
				AllowedHosts:          []string{"hooks.example.com", "10.0.0.7"},
				RequestTimeoutSeconds: 5,
				MaxAttempts:           3,
				MaxFindingsBytes:      65536,
			},
		},
		{
			name:      "allowed host with a scheme",
			callbacks: CallbacksConfig{AllowedHosts: []string{"https://hooks.example.com"}},
			wantErr:   "callbacks.allowed_hosts entry \"https://hooks.example.com\" must be a bare host name",
		},
		{
			name:      "allowed host with a port",
			callbacks: CallbacksConfig{AllowedHosts: []string{"hooks.example.com:443"}},
			wantErr:   "must be a bare host name",
		},
		{
			name:      "empty allowed host",
			callbacks: CallbacksConfig{AllowedHosts: []string{" "}},
			wantErr:   "must be a bare host name",
		},
		{
			name:      "negative attempts",
			callbacks: CallbacksConfig{MaxAttempts: -1},
			wantErr:   "callbacks.max_attempts must not be negative",
		},
		{
			name:      "negative findings limit",
			callbacks: CallbacksConfig{MaxFindingsBytes: -1},
			wantErr:   "callbacks.max_findings_bytes must not be negative",
		},
		{
			name:      "negative timeout",
			callbacks: CallbacksConfig{RequestTimeoutSeconds: -1},
			wantErr:   "callbacks.request_timeout_seconds must not be negative",
		},
		{
			name:      "secret key without a secret",
			callbacks: CallbacksConfig{SigningSecretKey: "hmac_key"},
			wantErr:   "callbacks.signing_secret_key is set but callbacks.signing_secret is not",
		},
		{
			name:      "allowed hosts without a secret",
			callbacks: CallbacksConfig{AllowedHosts: []string{"hooks.example.com"}},
			wantErr:   "callbacks.allowed_hosts is set but callbacks.signing_secret is not",
		},
		{
			name:      "secret without allowed hosts",
			callbacks: CallbacksConfig{SigningSecret: "osmia-callbacks"},
			wantErr:   "callbacks.signing_secret is set but callbacks.allowed_hosts is empty",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{Callbacks: tt.callbacks}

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

func TestValidate_ServiceAccountName(t *testing.T) {
	tests := []struct {
		name    string
		account string
		wantErr bool
	}{
		{name: "none configured", account: ""},
		{name: "valid name", account: "osmia-agent"},
		{name: "invalid characters", account: "Bad_Name", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{Execution: ExecutionConfig{ServiceAccountName: tt.account}}

			err := cfg.Validate()

			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "execution.service_account_name")
				return
			}
			assert.NoError(t, err)
		})
	}
}
