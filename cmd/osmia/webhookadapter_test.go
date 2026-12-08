package main

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/controller"
	"github.com/unitaryai/osmia/internal/webhook"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

// TestWebhookAdapterUsesAdmission checks that webhook tickets go through the
// controller's admission check: before job recovery a fresh controller
// refuses them with an error the webhook server answers with 503.
func TestWebhookAdapterUsesAdmission(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	adapter := &webhookAdapter{
		reconciler: controller.NewReconciler(&config.Config{}, logger),
		logger:     logger,
	}

	err := adapter.HandleWebhookEvent(context.Background(), "generic", []ticketing.Ticket{
		{ID: "T-1", Title: "First"},
		{ID: "T-2", Title: "Second"},
	})

	assert.ErrorIs(t, err, webhook.ErrTicketsNotReady)
}

// TestIncidentAdapterUsesAdmission checks that incident.io events go through
// the controller's admission check: before job recovery a fresh controller
// refuses them with an error the webhook server answers with 503.
func TestIncidentAdapterUsesAdmission(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	adapter := &incidentAdapter{
		reconciler: controller.NewReconciler(&config.Config{}, logger),
		logger:     logger,
	}

	err := adapter.HandleIncidentEvent(context.Background(), webhook.IncidentEvent{
		EventType: webhook.EventIncidentCreatedV2,
		Incident:  webhook.IncidentV2{ID: "01HZINCIDENT"},
	})

	assert.ErrorIs(t, err, webhook.ErrTicketsNotReady)
}
