package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/unitaryai/osmia/internal/controller"
	"github.com/unitaryai/osmia/internal/webhook"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

// webhookAdapter wraps the controller's Reconciler to satisfy the
// webhook.EventHandler interface, bridging webhook events into the
// controller's ticket processing pipeline.
type webhookAdapter struct {
	reconciler       *controller.Reconciler
	logger           *slog.Logger
	shortcutTickets  ticketing.Backend
	shortcutKeyField string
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
	if source == "shortcut" && a.shortcutTickets != nil {
		var err error
		tickets, err = a.readyShortcutTickets(ctx, tickets)
		if err != nil {
			return err
		}
	}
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

// readyShortcutTickets admits a webhook story only when it is first for its
// key among the stories currently ready in Shortcut.
func (a *webhookAdapter) readyShortcutTickets(ctx context.Context, events []ticketing.Ticket) ([]ticketing.Ticket, error) {
	ready, err := a.shortcutTickets.PollReadyTickets(ctx)
	if err != nil {
		return nil, err
	}

	firstByKey := make(map[string]ticketing.Ticket)
	byID := make(map[string]ticketing.Ticket, len(ready))
	for _, ticket := range ready {
		byID[ticket.ID] = ticket
		key := strings.TrimSpace(ticket.CustomFields[a.shortcutKeyField])
		first, found := firstByKey[key]
		if !found || ticket.ReadyAt.Before(first.ReadyAt) {
			firstByKey[key] = ticket
		}
	}

	var tickets []ticketing.Ticket
	for _, event := range events {
		ticket, found := byID[event.ID]
		if !found {
			continue
		}
		key := strings.TrimSpace(ticket.CustomFields[a.shortcutKeyField])
		if key == "" || firstByKey[key].ID == ticket.ID {
			tickets = append(tickets, ticket)
		}
	}
	return tickets, nil
}
