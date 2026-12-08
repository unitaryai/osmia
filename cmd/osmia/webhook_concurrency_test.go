package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/controller"
	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/pkg/engine/aider"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
	scticket "github.com/unitaryai/osmia/pkg/plugin/ticketing/shortcut"
)

func TestShortcutWebhookDefersNewerStoryForKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/workflows":
			_, _ = io.WriteString(w, "[]")
		case "/custom-fields":
			_, _ = io.WriteString(w, `[{"id":"key","name":"Use Case"}]`)
		case "/search/stories":
			if r.URL.Query().Get("next") == "older" {
				_, _ = io.WriteString(w, `{"data":[
					{"id":1,"workflow_state_id":500,"name":"First story","moved_at":"2026-01-01T00:00:00Z","description":"https://github.com/org/repo","custom_fields":[{"field_id":"key","value":"shared"}]}
				]}`)
				return
			}
			_, _ = io.WriteString(w, `{"data":[
				{"id":2,"workflow_state_id":500,"name":"Second story","moved_at":"2026-01-02T00:00:00Z","description":"https://github.com/org/repo","custom_fields":[{"field_id":"key","value":"shared"}]}
			],"next":"/search/stories?next=older"}`)
		case "/stories/1":
			_, _ = io.WriteString(w, `{"id":1,"workflow_state_id":500}`)
		case "/member":
			_, _ = io.WriteString(w, `{"id":"osmia-member"}`)
		case "/stories/1/comments", "/stories/1/labels":
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, "[]")
				return
			}
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	logger := testLogger()
	shortcut := scticket.NewShortcutBackend("test-token", 500, logger,
		scticket.WithBaseURL(server.URL), scticket.WithHTTPClient(server.Client()), scticket.WithCustomField("Use Case"))
	require.NoError(t, shortcut.Init(t.Context()))

	k8s := fake.NewSimpleClientset()
	cfg := &config.Config{
		Engines:     config.EnginesConfig{Default: "aider"},
		Concurrency: config.ConcurrencyConfig{KeyFrom: &config.ConcurrencyKeySource{CustomField: "Use Case"}},
	}
	ready := make(chan struct{})
	r := controller.NewReconciler(cfg, logger, controller.WithTicketing(shortcut),
		controller.WithStartupReady(func() { close(ready) }),
		controller.WithK8sClient(k8s), controller.WithNamespace(testNamespace),
		controller.WithEngine(aider.New()), controller.WithJobBuilder(jobbuilder.NewJobBuilder(testNamespace)))
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = r.Run(ctx, time.Hour)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("controller did not finish startup")
	}
	adapter := &webhookAdapter{reconciler: r, logger: logger, shortcutTickets: shortcut, shortcutKeyField: "Use Case"}

	jobs := k8s.BatchV1().Jobs(testNamespace)
	require.NoError(t, adapter.HandleWebhookEvent(t.Context(), "shortcut", []ticketing.Ticket{{ID: "2"}}))
	list, err := jobs.List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, list.Items)

	require.NoError(t, adapter.HandleWebhookEvent(t.Context(), "shortcut", []ticketing.Ticket{{ID: "1"}}))
	list, err = jobs.List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 1)
	assert.Contains(t, list.Items[0].Name, "tr-1-")
}
