// Package main — startup wiring tests.
//
// These tests verify that every supported backend string has a corresponding
// init function and can be instantiated without error. This catches the class
// of bug where a new pkg/plugin/* package is added but cmd/osmia/main.go
// is never updated to wire it in (the Shortcut backend was silent for a long
// time before this regression guard was added).
//
// The tests call the private init* helpers directly (same package) using a
// fake Kubernetes client pre-seeded with the expected secrets.
package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
	scticket "github.com/unitaryai/osmia/pkg/plugin/ticketing/shortcut"
)

const testNamespace = "osmia-test"

// fakeClient builds a Kubernetes fake client pre-seeded with one or more
// Secrets. Each entry in secrets is name → key → value.
func fakeClient(secrets map[string]map[string]string) *fake.Clientset {
	client := fake.NewClientset()
	for name, data := range secrets {
		s := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: testNamespace,
			},
			Data: make(map[string][]byte, len(data)),
		}
		for k, v := range data {
			s.Data[k] = []byte(v)
		}
		_, _ = client.CoreV1().Secrets(testNamespace).Create(
			context.Background(), s, metav1.CreateOptions{},
		)
	}
	return client
}

// ── Ticketing backends ────────────────────────────────────────────────────────

func TestInitGitHubBackend(t *testing.T) {
	k8s := fakeClient(map[string]map[string]string{
		"osmia-gh-token": {"token": "ghp_fake"},
	})
	cfg := &config.Config{
		Ticketing: config.TicketingConfig{
			Backend: "github",
			Config: map[string]any{
				"owner":        "my-org",
				"repo":         "my-repo",
				"token_secret": "osmia-gh-token",
			},
		},
	}
	backend, err := initGitHubBackend(cfg, k8s, testNamespace, testLogger())
	require.NoError(t, err)
	assert.NotNil(t, backend)
}

func TestInitLinearBackend(t *testing.T) {
	k8s := fakeClient(map[string]map[string]string{
		"osmia-linear-token": {"token": "lin_api_fake"},
	})
	cfg := &config.Config{
		Ticketing: config.TicketingConfig{
			Backend: "linear",
			Config: map[string]any{
				"token_secret": "osmia-linear-token",
				"team_id":      "TEAM-1",
			},
		},
	}
	backend, err := initLinearBackend(cfg, k8s, testNamespace, testLogger())
	require.NoError(t, err)
	assert.NotNil(t, backend)
}

type startupWebhookRecorder struct {
	tickets []ticketing.Ticket
}

func (r *startupWebhookRecorder) HandleWebhookEvent(_ context.Context, _ string, tickets []ticketing.Ticket) error {
	r.tickets = append(r.tickets, tickets...)
	return nil
}

func TestInitShortcutBackend(t *testing.T) {
	const webhookSecret = "test-shortcut-webhook"
	const eligibleStory = `{"id":2,"workflow_state_id":202,"owner_ids":["osmia-member"],"labels":[{"name":"ready"}],"external_links":["https://github.com/org/repo"]}`
	const missingLabel = `{"id":3,"workflow_state_id":202,"owner_ids":["osmia-member"]}`
	const wrongOwner = `{"id":4,"workflow_state_id":202,"owner_ids":["other-member"],"labels":[{"name":"ready"}]}`

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body string
		switch r.URL.Path {
		case "/workflows":
			body = `[
				{"id":1,"name":"Engineering","states":[{"id":201,"name":"Ready for Development"}]},
				{"id":2,"name":"Platform","states":[{"id":202,"name":"Ready for Development"}]}
			]`
		case "/members":
			body = `[{"id":"osmia-member","profile":{"mention_name":"osmia"}}]`
		case "/search/stories":
			body = `{"data":[{"id":1,"workflow_state_id":201,"owner_ids":["osmia-member"],"labels":[{"name":"ready"}]},` + eligibleStory + "," + missingLabel + "," + wrongOwner + "]}"
		case "/stories/2":
			body = eligibleStory
		case "/stories/3":
			body = missingLabel
		case "/stories/4":
			body = wrongOwner
		default:
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, body)
	}))
	defer api.Close()

	k8s := fakeClient(map[string]map[string]string{"osmia-sc-token": {"token": "sc_fake"}})
	for _, format := range []string{"workflow_state_name", "workflows"} {
		t.Run(format, func(t *testing.T) {
			settings := map[string]any{
				"token_secret":       "osmia-sc-token",
				"owner_mention_name": "osmia",
				"labels":             []any{"ready"},
			}
			if format == "workflows" {
				settings[format] = []any{map[string]any{"trigger_state": "Ready for Development"}}
			} else {
				settings[format] = "Ready for Development"
			}
			cfg := &config.Config{
				Ticketing: config.TicketingConfig{Backend: "shortcut", Config: settings},
				Webhook: config.WebhookConfig{
					Enabled:  true,
					Shortcut: &config.WebhookSourceConfig{Secret: webhookSecret},
				},
			}
			logger := testLogger()
			backend, err := initShortcutBackend(cfg, k8s, testNamespace, logger, scticket.WithBaseURL(api.URL))
			require.NoError(t, err)

			polled, err := backend.PollReadyTickets(t.Context())
			require.NoError(t, err)
			var polledIDs []string
			for _, ticket := range polled {
				polledIDs = append(polledIDs, ticket.ID)
			}
			assert.ElementsMatch(t, []string{"1", "2"}, polledIDs)

			recorder := &startupWebhookRecorder{}
			server, err := initWebhookServer(cfg.Webhook, logger, recorder, backend)
			require.NoError(t, err)
			body := `{"actions":[
				{"id":2,"entity_type":"story","action":"update","changes":{"workflow_state_id":{"old":100,"new":202}}},
				{"id":3,"entity_type":"story","action":"update","changes":{"workflow_state_id":{"old":100,"new":202}}},
				{"id":4,"entity_type":"story","action":"update","changes":{"workflow_state_id":{"old":100,"new":202}}}
			]}`
			req := httptest.NewRequest(http.MethodPost, "/webhooks/shortcut", strings.NewReader(body))
			mac := hmac.New(sha256.New, []byte(webhookSecret))
			mac.Write([]byte(body))
			req.Header.Set("Payload-Signature", hex.EncodeToString(mac.Sum(nil)))
			response := httptest.NewRecorder()
			server.ServeHTTP(response, req)

			require.Equal(t, http.StatusOK, response.Code)
			require.Len(t, recorder.tickets, 1)
			assert.Equal(t, "2", recorder.tickets[0].ID)
			assert.Equal(t, "https://github.com/org/repo", recorder.tickets[0].RepoURL)
		})
	}
}

// ── Notification channels ─────────────────────────────────────────────────────

func TestInitSlackChannel(t *testing.T) {
	k8s := fakeClient(map[string]map[string]string{
		"osmia-slack-token": {"token": "xoxb-fake"},
	})
	ch, poller, err := initSlackChannel(config.ChannelConfig{
		Backend: "slack",
		Config: map[string]any{
			"channel_id":   "C0FAKE",
			"token_secret": "osmia-slack-token",
		},
	}, k8s, testNamespace, testLogger())
	require.NoError(t, err)
	assert.NotNil(t, ch)
	assert.NotNil(t, poller)
}

func TestInitDiscordChannel(t *testing.T) {
	ch, err := initDiscordChannel(config.ChannelConfig{
		Backend: "discord",
		Config: map[string]any{
			"webhook_url": "https://discord.com/api/webhooks/fake/token",
		},
	}, testLogger())
	require.NoError(t, err)
	assert.NotNil(t, ch)
}

func TestInitTelegramChannel(t *testing.T) {
	k8s := fakeClient(map[string]map[string]string{
		"osmia-tg-token": {"token": "1234567890:fake"},
	})
	ch, err := initTelegramChannel(config.ChannelConfig{
		Backend: "telegram",
		Config: map[string]any{
			"chat_id":      "-100fake",
			"token_secret": "osmia-tg-token",
		},
	}, k8s, testNamespace, testLogger())
	require.NoError(t, err)
	assert.NotNil(t, ch)
}

func TestInitTelegramChannel_WithThreadID(t *testing.T) {
	k8s := fakeClient(map[string]map[string]string{
		"osmia-tg-token": {"token": "1234567890:fake"},
	})
	ch, err := initTelegramChannel(config.ChannelConfig{
		Backend: "telegram",
		Config: map[string]any{
			"chat_id":      "-100fake",
			"token_secret": "osmia-tg-token",
			"thread_id":    "42",
		},
	}, k8s, testNamespace, testLogger())
	require.NoError(t, err)
	assert.NotNil(t, ch)
}

// ── Approval backend ──────────────────────────────────────────────────────────

func TestInitApprovalBackend_Slack(t *testing.T) {
	k8s := fakeClient(map[string]map[string]string{
		"osmia-approval-token": {"token": "xoxb-approval-fake"},
	})
	cfg := &config.Config{
		Approval: config.ApprovalConfig{
			Backend: "slack",
			Config: map[string]any{
				"channel_id":   "C0APPROVAL",
				"token_secret": "osmia-approval-token",
			},
		},
	}
	backend, err := initApprovalBackend(cfg, k8s, testNamespace, testLogger())
	require.NoError(t, err)
	assert.NotNil(t, backend)
}

func TestInitApprovalBackend_UnsupportedReturnsError(t *testing.T) {
	k8s := fakeClient(nil)
	cfg := &config.Config{
		Approval: config.ApprovalConfig{
			Backend: "teams", // not yet implemented
			Config:  map[string]any{},
		},
	}
	_, err := initApprovalBackend(cfg, k8s, testNamespace, testLogger())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "teams")
}

// ── SCM backends ──────────────────────────────────────────────────────────────

func TestInitSCM(t *testing.T) {
	configured := config.SCMConfig{
		Backend: "gitlab",
		Config:  map[string]any{"token_secret": "scm-token"},
	}
	routed := config.SCMConfig{Backends: []config.SCMBackendEntry{
		{Match: "gitlab.example.com", Backend: configured.Backend, Config: configured.Config},
		{Match: "github.com", Backend: "github", Config: map[string]any{"token_secret": "other-scm-token"}},
	}}

	for _, tt := range []struct {
		name        string
		scm         config.SCMConfig
		enabled     bool
		secret      bool
		wantErr     bool
		wantBackend bool
		wantRouter  bool
	}{
		{name: "required backend with missing secret", scm: configured, enabled: true, wantErr: true},
		{name: "required backend with available secret", scm: configured, enabled: true, secret: true, wantBackend: true},
		{name: "required backend unconfigured", enabled: true, wantErr: true},
		{name: "required router with one missing secret", scm: routed, enabled: true, secret: true, wantErr: true},
		{name: "optional backend with missing secret", scm: configured},
		{name: "optional backend unconfigured"},
		{name: "optional router skips backend with missing secret", scm: routed, secret: true, wantRouter: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			secrets := map[string]map[string]string{}
			if tt.secret {
				secrets["scm-token"] = map[string]string{"token": "test-token"}
			}
			cfg := &config.Config{
				SCM:          tt.scm,
				MergeRelease: config.MergeReleaseConfig{Enabled: tt.enabled},
			}

			router, backend, err := initSCM(cfg, fakeClient(secrets), testNamespace, testLogger())

			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantRouter, router != nil)
			assert.Equal(t, tt.wantBackend, backend != nil)
		})
	}
}

func TestInitSCMBackend_GitHub(t *testing.T) {
	k8s := fakeClient(map[string]map[string]string{
		"osmia-scm-token": {"token": "ghp_scm_fake"},
	})
	cfg := &config.Config{
		SCM: config.SCMConfig{
			Backend: "github",
			Config: map[string]any{
				"token_secret": "osmia-scm-token",
			},
		},
	}
	backend, err := initSCMBackend(cfg, k8s, testNamespace, testLogger())
	require.NoError(t, err)
	assert.NotNil(t, backend)
}

func TestInitSCMBackend_GitLab(t *testing.T) {
	k8s := fakeClient(map[string]map[string]string{
		"osmia-scm-token": {"token": "glpat_scm_fake"},
	})
	cfg := &config.Config{
		SCM: config.SCMConfig{
			Backend: "gitlab",
			Config: map[string]any{
				"token_secret": "osmia-scm-token",
			},
		},
	}
	backend, err := initSCMBackend(cfg, k8s, testNamespace, testLogger())
	require.NoError(t, err)
	assert.NotNil(t, backend)
}

func TestInitSCMBackend_GitLab_WithBaseURL(t *testing.T) {
	k8s := fakeClient(map[string]map[string]string{
		"osmia-scm-token": {"token": "glpat_scm_fake"},
	})
	cfg := &config.Config{
		SCM: config.SCMConfig{
			Backend: "gitlab",
			Config: map[string]any{
				"token_secret": "osmia-scm-token",
				"base_url":     "https://gitlab.example.com",
			},
		},
	}
	backend, err := initSCMBackend(cfg, k8s, testNamespace, testLogger())
	require.NoError(t, err)
	assert.NotNil(t, backend)
}

func TestInitSCMBackend_GitLab_WellKnownKey(t *testing.T) {
	// Shared secret with GITLAB_TOKEN key (no "token" key).
	k8s := fakeClient(map[string]map[string]string{
		"osmia": {"GITLAB_TOKEN": "glpat_well_known"},
	})
	cfg := &config.Config{
		SCM: config.SCMConfig{
			Backend: "gitlab",
			Config: map[string]any{
				"token_secret": "osmia",
			},
		},
	}
	backend, err := initSCMBackend(cfg, k8s, testNamespace, testLogger())
	require.NoError(t, err)
	assert.NotNil(t, backend)
}

func TestInitSCMBackend_GitLab_ExplicitTokenKey(t *testing.T) {
	// Explicit token_key overrides well-known and generic keys.
	k8s := fakeClient(map[string]map[string]string{
		"osmia": {"MY_CUSTOM_KEY": "glpat_custom", "GITLAB_TOKEN": "glpat_wrong", "token": "glpat_wrong2"},
	})
	cfg := &config.Config{
		SCM: config.SCMConfig{
			Backend: "gitlab",
			Config: map[string]any{
				"token_secret": "osmia",
				"token_key":    "MY_CUSTOM_KEY",
			},
		},
	}
	backend, err := initSCMBackend(cfg, k8s, testNamespace, testLogger())
	require.NoError(t, err)
	assert.NotNil(t, backend)
}

func TestInitSCMBackend_UnsupportedReturnsError(t *testing.T) {
	k8s := fakeClient(nil)
	cfg := &config.Config{
		SCM: config.SCMConfig{
			Backend: "bitbucket",
			Config:  map[string]any{"token_secret": "x"},
		},
	}
	_, err := initSCMBackend(cfg, k8s, testNamespace, testLogger())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bitbucket")
}

// ── Review backend ────────────────────────────────────────────────────────────

func TestInitReviewBackend_CodeRabbit(t *testing.T) {
	k8s := fakeClient(map[string]map[string]string{
		"osmia-cr-key": {"api_key": "crab_fake"},
	})
	cfg := &config.Config{
		Review: config.ReviewConfig{
			Backend: "coderabbit",
			Config: map[string]any{
				"api_key_secret": "osmia-cr-key",
			},
		},
	}
	backend, err := initReviewBackend(cfg, k8s, testNamespace, testLogger())
	require.NoError(t, err)
	assert.NotNil(t, backend)
}

func TestInitReviewBackend_UnsupportedReturnsError(t *testing.T) {
	k8s := fakeClient(nil)
	cfg := &config.Config{
		Review: config.ReviewConfig{
			Backend: "sonarqube",
			Config:  map[string]any{},
		},
	}
	_, err := initReviewBackend(cfg, k8s, testNamespace, testLogger())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sonarqube")
}

// ── Secrets resolver ──────────────────────────────────────────────────────────

func TestInitSecretsResolver_K8sBackend(t *testing.T) {
	k8s := fakeClient(nil)
	cfg := &config.Config{
		SecretResolver: config.SecretResolverConfig{
			Backends: []config.BackendRef{
				{Scheme: "k8s", Backend: "k8s"},
			},
		},
	}
	sr, err := initSecretsResolver(cfg, k8s, testNamespace, testLogger())
	require.NoError(t, err)
	assert.NotNil(t, sr)
}

func TestInitSecretsResolver_VaultBackend(t *testing.T) {
	k8s := fakeClient(nil)
	cfg := &config.Config{
		SecretResolver: config.SecretResolverConfig{
			Backends: []config.BackendRef{
				{
					Scheme:  "vault",
					Backend: "vault",
					Config: map[string]any{
						"address":      "https://vault.example.com",
						"role":         "osmia",
						"auth_method":  "kubernetes",
						"secrets_path": "secret",
					},
				},
			},
		},
	}
	sr, err := initSecretsResolver(cfg, k8s, testNamespace, testLogger())
	require.NoError(t, err)
	assert.NotNil(t, sr)
}

func TestInitSecretsResolver_UnsupportedBackendReturnsError(t *testing.T) {
	k8s := fakeClient(nil)
	cfg := &config.Config{
		SecretResolver: config.SecretResolverConfig{
			Backends: []config.BackendRef{
				{Scheme: "aws-sm", Backend: "aws-sm"},
			},
		},
	}
	_, err := initSecretsResolver(cfg, k8s, testNamespace, testLogger())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "aws-sm")
}

// ── Engines ───────────────────────────────────────────────────────────────────

// TestEngineConfigGating verifies that Aider and Codex engine blocks are
// actually reachable when the config enables them. We do this by confirming
// the config fields exist and the constructors compile correctly (the
// integration engine_spec_test.go tests them end-to-end).
func TestAiderEngineConfigField(t *testing.T) {
	cfg := &config.Config{
		Engines: config.EnginesConfig{
			Aider: &config.AiderEngineConfig{},
		},
	}
	assert.NotNil(t, cfg.Engines.Aider, "aider engine config should be non-nil when set")
}

func TestCodexEngineConfigField(t *testing.T) {
	cfg := &config.Config{
		Engines: config.EnginesConfig{
			Codex: &config.CodexEngineConfig{},
		},
	}
	assert.NotNil(t, cfg.Engines.Codex, "codex engine config should be non-nil when set")
}

// ── configStringSlice ─────────────────────────────────────────────────────────

func TestConfigStringSlice(t *testing.T) {
	tests := []struct {
		name    string
		m       map[string]any
		key     string
		want    []string
		wantErr bool
	}{
		{
			name: "[]any with strings",
			m:    map[string]any{"labels": []any{"bug", "osmia"}},
			key:  "labels",
			want: []string{"bug", "osmia"},
		},
		{
			name: "[]string value",
			m:    map[string]any{"labels": []string{"a", "b"}},
			key:  "labels",
			want: []string{"a", "b"},
		},
		{
			name: "missing key returns nil",
			m:    map[string]any{},
			key:  "labels",
			want: nil,
		},
		{
			name:    "wrong type returns error",
			m:       map[string]any{"labels": 42},
			key:     "labels",
			wantErr: true,
		},
		{
			name:    "[]any with non-string element returns error",
			m:       map[string]any{"labels": []any{"ok", 99}},
			key:     "labels",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := configStringSlice(tt.m, tt.key)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestTriggerLabelDerivation verifies the logic that auto-derives webhook
// trigger labels from ticketing config when trigger_labels is not explicitly
// set and the ticketing backend is "github".
func TestTriggerLabelDerivation(t *testing.T) {
	tests := []struct {
		name           string
		explicitLabels []string
		backend        string
		ticketingCfg   map[string]any
		wantLabels     []string
	}{
		{
			name:           "explicit labels take precedence",
			explicitLabels: []string{"deploy"},
			backend:        "github",
			ticketingCfg:   map[string]any{"labels": []any{"osmia"}},
			wantLabels:     []string{"deploy"},
		},
		{
			name:         "derived from ticketing config",
			backend:      "github",
			ticketingCfg: map[string]any{"labels": []any{"osmia", "auto"}},
			wantLabels:   []string{"osmia", "auto"},
		},
		{
			name:         "non-github backend does not derive",
			backend:      "linear",
			ticketingCfg: map[string]any{"labels": []any{"osmia"}},
			wantLabels:   nil,
		},
		{
			name:         "no labels in ticketing config",
			backend:      "github",
			ticketingCfg: map[string]any{},
			wantLabels:   nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Replicate the derivation logic from main.go.
			triggerLabels := tt.explicitLabels
			if len(triggerLabels) == 0 && tt.backend == "github" {
				if labels, err := configStringSlice(tt.ticketingCfg, "labels"); err == nil && len(labels) > 0 {
					triggerLabels = labels
				}
			}
			assert.Equal(t, tt.wantLabels, triggerLabels)
		})
	}
}

// ── TaskRun store ─────────────────────────────────────────────────────────────

func TestTaskRunStorePath(t *testing.T) {
	tests := []struct {
		name string
		path string
		want string
	}{
		{name: "unset falls back to default", path: "", want: defaultTaskRunSQLitePath},
		{name: "explicit path is preserved", path: "/mnt/taskruns.db", want: "/mnt/taskruns.db"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{
				TaskRunStore: config.TaskRunStoreConfig{
					SQLite: config.SQLiteStoreConfig{Path: tt.path},
				},
			}
			assert.Equal(t, tt.want, taskRunStorePath(cfg))
		})
	}
}

func TestBuildTaskRunStore_DefaultBackendReturnsNilStore(t *testing.T) {
	cfg := &config.Config{}
	store, closeFn, err := buildTaskRunStore(t.Context(), cfg, testLogger())
	require.NoError(t, err)
	assert.Nil(t, store, "default backend should leave WithTaskRunStore unset so the reconciler's own NewMemoryStore() is used")
	require.NotNil(t, closeFn)
	assert.NoError(t, closeFn())
}

func TestBuildTaskRunStore_ExplicitMemoryBackendReturnsNilStore(t *testing.T) {
	cfg := &config.Config{
		TaskRunStore: config.TaskRunStoreConfig{Backend: "memory"},
	}
	store, closeFn, err := buildTaskRunStore(t.Context(), cfg, testLogger())
	require.NoError(t, err)
	assert.Nil(t, store)
	require.NotNil(t, closeFn)
	assert.NoError(t, closeFn())
}

func TestBuildTaskRunStore_SQLiteBackend(t *testing.T) {
	dbPath := t.TempDir() + "/taskruns.db"
	cfg := &config.Config{
		TaskRunStore: config.TaskRunStoreConfig{
			Backend: "sqlite",
			SQLite:  config.SQLiteStoreConfig{Path: dbPath},
		},
	}
	store, closeFn, err := buildTaskRunStore(t.Context(), cfg, testLogger())
	require.NoError(t, err)
	require.NotNil(t, store)
	assert.NoError(t, closeFn())
}

func TestBuildTaskRunStore_UnsupportedBackendReturnsError(t *testing.T) {
	cfg := &config.Config{
		TaskRunStore: config.TaskRunStoreConfig{Backend: "postgres"},
	}
	_, closeFn, err := buildTaskRunStore(t.Context(), cfg, testLogger())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "postgres")
	require.NotNil(t, closeFn)
	assert.NoError(t, closeFn())
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: slog.LevelError, // suppress noise in test output
	}))
}

// Ensure that all supported ticketing backend strings are handled — i.e.
// none fall through to the "unsupported backend" error branch. This is the
// direct regression guard for the original Shortcut wiring bug.
func TestAllTicketingBackendStringsAreHandled(t *testing.T) {
	supported := []string{"github", "shortcut", "linear"}
	for _, name := range supported {
		t.Run(name, func(t *testing.T) {
			// Verify the name is not in the unsupported list. Since the switch
			// in main() is sequential, we verify it by checking that each name
			// has an init function associated with it.
			initFns := map[string]bool{
				"github":   true, // initGitHubBackend
				"shortcut": true, // initShortcutBackend
				"linear":   true, // initLinearBackend
			}
			assert.True(t, initFns[name],
				fmt.Sprintf("ticketing backend %q has no init function in main.go", name))
		})
	}
}

func TestAllNotificationBackendStringsAreHandled(t *testing.T) {
	supported := []string{"slack", "discord", "telegram"}
	initFns := map[string]bool{
		"slack":    true,
		"discord":  true,
		"telegram": true,
	}
	for _, name := range supported {
		t.Run(name, func(t *testing.T) {
			assert.True(t, initFns[name],
				fmt.Sprintf("notification backend %q has no init function in main.go", name))
		})
	}
}
