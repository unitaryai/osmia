package controller

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

type jobCreateTransport func(*http.Request) (*http.Response, error)

func (f jobCreateTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestTicketJobCreateHasThirtySecondDeadline(t *testing.T) {
	var requestDeadline time.Time
	client, err := kubernetes.NewForConfig(&rest.Config{
		Host: "http://kubernetes.invalid",
		Transport: jobCreateTransport(func(req *http.Request) (*http.Response, error) {
			requestDeadline, _ = req.Context().Deadline()
			return &http.Response{
				StatusCode: http.StatusCreated,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"kind":"Job","apiVersion":"batch/v1"}`)),
			}, nil
		}),
	})
	require.NoError(t, err)
	cfg := testConfig()
	cfg.Engines.Default = "codex"
	r := NewReconciler(cfg, testLogger(), WithK8sClient(client), WithNamespace(recoveryNamespace),
		WithTicketing(newMockTicketing(nil)), WithJobBuilder(&mockJobBuilder{}), WithEngine(&mockEngine{name: "codex"}))

	start := time.Now()
	require.NoError(t, r.ProcessTicket(t.Context(), keyedStory("1", "one", start)))
	assert.WithinRange(t, requestDeadline, start.Add(30*time.Second), time.Now().Add(30*time.Second))
}
