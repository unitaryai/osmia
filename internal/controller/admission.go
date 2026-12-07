package controller

import (
	"context"
	"errors"
	"fmt"

	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/webhook"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

// AdmitTicket processes ticket if the controller may start new work, and
// is how both polled tickets and tickets delivered by webhook are launched.
// It refuses with an error wrapping webhook.ErrTicketsNotReady until the
// Jobs a previous process left running have been adopted, and with one
// wrapping webhook.ErrTicketsAtCapacity when the concurrent job limit is
// reached. A ticket whose run is still in progress launches nothing, so it
// is passed on even at the limit, and ProcessTicket skips it.
//
// The checks and the launch happen under admissionMu, which review task
// submissions hold too, so neither path can take a slot between the other's
// check and its launch. Any other error is ProcessTicket's.
func (r *Reconciler) AdmitTicket(ctx context.Context, ticket ticketing.Ticket) error {
	return r.admitTicket(ctx, r.ticketProvider(), ticket)
}

// AdmitWebhookTicket admits a ticket using the authenticated source as its provider.
func (r *Reconciler) AdmitWebhookTicket(ctx context.Context, provider string, ticket ticketing.Ticket) error {
	return r.admitTicket(ctx, provider, ticket)
}

func (r *Reconciler) admitTicket(ctx context.Context, provider string, ticket ticketing.Ticket) error {
	r.admissionMu.Lock()
	defer r.admissionMu.Unlock()

	return r.processTicket(ctx, provider, ticket, r.checkTicketAdmission)
}

func (r *Reconciler) checkTicketAdmission() error {
	if !r.jobsRecovered.Load() || r.shadowRecoveryPending.Load() {
		return webhook.ErrTicketsNotReady
	}
	if active, limit := r.activeJobCount(), r.maxConcurrentJobs(); active >= limit {
		return fmt.Errorf("%w: %d of %d jobs active", webhook.ErrTicketsAtCapacity, active, limit)
	}
	return nil
}

// admitPolledTickets admits polled tickets in order. It stops at the first
// one refused for capacity or recovery, leaving it and the rest for a later
// poll, since they are still ready in the ticketing backend. A ticket that
// fails for any other reason is logged and the rest are still admitted.
func (r *Reconciler) admitPolledTickets(ctx context.Context, tickets []ticketing.Ticket) {
	for _, ticket := range tickets {
		if !r.admitPolledTicket(ctx, ticket) {
			return
		}
	}
}

func (r *Reconciler) admitPolledTicket(ctx context.Context, ticket ticketing.Ticket) bool {
	err := r.AdmitTicket(ctx, ticket)
	if errors.Is(err, webhook.ErrTicketsAtCapacity) || errors.Is(err, webhook.ErrTicketsNotReady) {
		r.logger.InfoContext(ctx, "leaving remaining tickets for a later poll", "reason", err.Error())
		return false
	}
	if err != nil {
		r.logger.ErrorContext(ctx, "failed to process ticket", "ticket_id", ticket.ID, "error", err)
	}
	return true
}

// admitFollowUps launches review follow-ups, after any held back by an
// earlier poll, while the controller is below its concurrent job limit.
// Each is checked with a fresh count under admissionMu, like tickets and
// review tasks, so a review task accepted while the tickets were being
// polled is counted. The first follow-up refused, and those after it, are
// kept in order for a later poll rather than dropped, since the review
// poller has already handed them over.
func (r *Reconciler) admitFollowUps(ctx context.Context, reqs []reviewpoller.FollowUpRequest) {
	r.admissionMu.Lock()
	defer r.admissionMu.Unlock()

	queue := append(r.pendingFollowUps, reqs...)
	r.pendingFollowUps = nil
	for i, req := range queue {
		if active, limit := r.activeJobCount(), r.maxConcurrentJobs(); !r.jobsRecovered.Load() || active >= limit {
			r.pendingFollowUps = queue[i:]
			r.logger.InfoContext(ctx, "holding review follow-ups for a later poll",
				"held", len(r.pendingFollowUps),
				"active", active,
				"max", limit,
			)
			return
		}
		r.processFollowUpTask(ctx, req)
	}
}

// ticketIdempotencyKey is the key a ticket's first run is tracked under.
func ticketIdempotencyKey(ticketID string) string {
	return ticketID + "-1"
}
