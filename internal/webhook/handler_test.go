package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

// mockEventHandler records calls to HandleWebhookEvent for testing.
type mockEventHandler struct {
	calls []mockHandlerCall
	err   error
}

type mockHandlerCall struct {
	source  string
	tickets []ticketing.Ticket
}

func (m *mockEventHandler) HandleWebhookEvent(_ context.Context, source string, tickets []ticketing.Ticket) error {
	m.calls = append(m.calls, mockHandlerCall{source: source, tickets: tickets})
	return m.err
}

func TestWebhookEvent_Fields(t *testing.T) {
	event := WebhookEvent{
		Source:     "github",
		Tickets:    []ticketing.Ticket{{ID: "1", Title: "Test"}},
		RawPayload: []byte(`{"test": true}`),
	}

	assert.Equal(t, "github", event.Source)
	assert.Len(t, event.Tickets, 1)
	assert.Equal(t, "1", event.Tickets[0].ID)
	assert.JSONEq(t, `{"test": true}`, string(event.RawPayload))
}

// TestWebhookEventRefusals checks the answer a webhook gets when the handler
// refuses its tickets: 429 or 503 with Retry-After for a refusal the sender
// should retry later, and 500 for any other error.
func TestWebhookEventRefusals(t *testing.T) {
	tests := []struct {
		name           string
		err            error
		wantStatus     int
		wantRetryAfter string
	}{
		{
			name:           "at the concurrent job limit",
			err:            fmt.Errorf("%w: 1 of 1 jobs active", ErrTicketsAtCapacity),
			wantStatus:     http.StatusTooManyRequests,
			wantRetryAfter: "60",
		},
		{
			name:           "still recovering running jobs",
			err:            ErrTicketsNotReady,
			wantStatus:     http.StatusServiceUnavailable,
			wantRetryAfter: "30",
		},
		{
			name:       "any other error",
			err:        fmt.Errorf("handler failed"),
			wantStatus: http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const secret = "test-secret"
			srv, err := NewServer(testLogger(), &mockEventHandler{err: tt.err}, WithGenericConfig(&GenericConfig{
				AuthMode:     GenericAuthHMAC,
				Secret:       secret,
				FieldMapping: map[string]string{"id": "id", "title": "title"},
			}))
			require.NoError(t, err)
			body, err := json.Marshal(map[string]any{"id": "1", "title": "Test"})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "/webhooks/generic", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Webhook-Signature", computeGenericHMACSignature(body, secret))
			rec := httptest.NewRecorder()

			srv.ServeHTTP(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantRetryAfter, rec.Header().Get("Retry-After"))
		})
	}
}
