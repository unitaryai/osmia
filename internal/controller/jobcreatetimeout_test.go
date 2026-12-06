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

	"github.com/unitaryai/osmia/internal/taskrun"
)

type jobCreateTransport func(*http.Request) (*http.Response, error)

func (f jobCreateTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestJobCreateHasThirtySecondDeadline(t *testing.T) {
	for _, tt := range []struct {
		name    string
		claimed bool
	}{
		{name: "unclaimed"},
		{name: "claimed", claimed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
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
			r := NewReconciler(testConfig(), testLogger(), WithK8sClient(client), WithNamespace(recoveryNamespace))
			tr := taskrun.New("tr-1", "story-1", "story", "codex")
			tr.Claimed = tt.claimed
			start := time.Now()
			_, err = r.createInitialJob(t.Context(), tr, agentJob("job-1"))
			require.NoError(t, err)
			require.False(t, requestDeadline.IsZero(), "the Job create request must have a deadline")
			assert.True(t, !requestDeadline.Before(start.Add(30*time.Second)))
			assert.True(t, !requestDeadline.After(time.Now().Add(30*time.Second)))
			if tt.claimed {
				saved, err := r.taskRunStore.Get(t.Context(), tr.ID)
				require.NoError(t, err)
				assert.True(t, requestDeadline.Equal(saved.JobCreateDeadline))
			}
		})
	}
}
