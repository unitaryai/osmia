package main

import (
	"context"
	"errors"
	"log/slog"

	"github.com/unitaryai/osmia/internal/controller"
	"github.com/unitaryai/osmia/internal/webhook"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

// webhookAdapter wraps the controller's Reconciler to satisfy the
// webhook.EventHandler interface, bridging webhook events into the
// controller's ticket processing pipeline.
type webhookAdapter struct {
	reconciler *controller.Reconciler
	logger     *slog.Logger
}

// HandleWebhookEvent feeds parsed webhook tickets into the controller,
// through the same admission check as polled tickets and review tasks.
// An error is returned if any ticket fails to process so that the webhook
// server responds with a non-2xx status and the sender can retry. A ticket
// refused at the concurrent job limit, or before job recovery, stops the
// batch: the rest would be refused too, and when the sender delivers the
// event again the tickets already launched are skipped as in progress.
func (a *webhookAdapter) HandleWebhookEvent(ctx context.Context, source string, tickets []ticketing.Ticket) error {
	a.logger.Info("processing webhook event",
		"source", source,
		"ticket_count", len(tickets),
	)
	var firstErr error
	for i := range tickets {
		err := a.reconciler.AdmitWebhookTicket(ctx, source, tickets[i])
		if errors.Is(err, webhook.ErrTicketsAtCapacity) || errors.Is(err, webhook.ErrTicketsNotReady) {
			return err
		}
		if err != nil {
			a.logger.Error("failed to process webhook ticket",
				"source", source,
				"ticket_id", tickets[i].ID,
				"error", err,
			)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}
