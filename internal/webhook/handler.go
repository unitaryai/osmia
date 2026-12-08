// Package webhook provides an HTTP server that receives webhook events from
// ticketing backends and approval channels, validates their signatures, and
// feeds parsed tickets into the controller's reconciliation loop.
package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

// Errors an EventHandler wraps when it refuses tickets for now, so the
// sender can deliver them again later. Any other error is answered with 500.
var (
	// ErrTicketsAtCapacity marks tickets refused because the controller is
	// running as many jobs as it may. It is answered with 429 and a
	// Retry-After header.
	ErrTicketsAtCapacity = errors.New("at the concurrent job limit")

	// ErrTicketsNotReady marks tickets refused because the controller has
	// not finished recovering the jobs a previous process left running, so
	// it cannot yet tell whether it has capacity. It is answered with 503
	// and a Retry-After header.
	ErrTicketsNotReady = errors.New("the controller is still starting up")
)

// EventHandler is the interface that consumers must implement to receive
// parsed webhook events. Typically the controller's reconciliation loop
// implements this to enqueue tickets for processing.
type EventHandler interface {
	// HandleWebhookEvent processes a batch of tickets extracted from an
	// incoming webhook request. The source parameter identifies which
	// webhook backend produced the event (e.g. "github", "gitlab"). An
	// error wrapping ErrTicketsAtCapacity or ErrTicketsNotReady asks the
	// sender to deliver the event again later.
	HandleWebhookEvent(ctx context.Context, source string, tickets []ticketing.Ticket) error
}

// WebhookEvent represents a parsed webhook delivery. It contains the
// extracted tickets along with metadata about the original request.
type WebhookEvent struct {
	// Source identifies the webhook backend (e.g. "github", "gitlab", "slack").
	Source string `json:"source"`

	// Tickets contains the ticketing items extracted from the payload.
	Tickets []ticketing.Ticket `json:"tickets"`

	// RawPayload holds the original request body for auditing or debugging.
	RawPayload json.RawMessage `json:"raw_payload"`

	// ReceivedAt records when the webhook was received by the server.
	ReceivedAt time.Time `json:"received_at"`
}

// writeEventError answers a webhook whose tickets the EventHandler did not
// accept. Tickets refused for capacity or start-up get 429 or 503 with a
// Retry-After header, so a sender that retries delivers them again later;
// any other error gets 500. Bodies are plain text, like the rest of the
// /webhooks/* answers.
func (s *Server) writeEventError(w http.ResponseWriter, source string, err error) {
	switch {
	case errors.Is(err, ErrTicketsAtCapacity):
		s.logger.Info("webhook tickets refused: at the concurrent job limit",
			slog.String("source", source), slog.String("error", err.Error()))
		w.Header().Set("Retry-After", strconv.Itoa(atCapacityRetryAfterSeconds))
		http.Error(w, ErrTicketsAtCapacity.Error(), http.StatusTooManyRequests)
	case errors.Is(err, ErrTicketsNotReady):
		s.logger.Info("webhook tickets refused: controller still recovering running jobs",
			slog.String("source", source))
		w.Header().Set("Retry-After", strconv.Itoa(notReadyRetryAfterSeconds))
		http.Error(w, ErrTicketsNotReady.Error(), http.StatusServiceUnavailable)
	default:
		s.logger.Error("failed to handle "+source+" webhook event", slog.String("error", err.Error()))
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}
