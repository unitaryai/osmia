package controller

import (
	"context"
	"errors"
	"fmt"

	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/webhook"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

// AdmitTicket processes ticket if the controller may start new work, and
// is how both polled tickets and tickets delivered by webhook are launched.
// It refuses with an error wrapping webhook.ErrTicketsNotReady until the
// Jobs a previous process left running have been adopted and shadow recovery
// has finished, and with one wrapping webhook.ErrTicketsAtCapacity when the
// concurrent job limit is reached. A ticket whose run is still in progress
// is accepted without launching anything, even at the limit.
//
// Tickets, incidents and review tasks hold admissionMu across the checks
// and launch so they share one concurrent job limit.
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

	return r.processTicket(ctx, provider, ticket, r.checkAdmission)
}

// AdmitIncidentEvent processes an incident.io event if the controller may
// start new work, and is how events delivered to the incident.io webhook
// are launched. It refuses like AdmitTicket, with errors wrapping
// webhook.ErrTicketsNotReady or webhook.ErrTicketsAtCapacity, and accepts
// an event whose run is still in progress without calling
// ProcessIncidentEvent, even at the limit. Any other error is ProcessIncidentEvent's.
func (r *Reconciler) AdmitIncidentEvent(ctx context.Context, evt webhook.IncidentEvent) error {
	r.admissionMu.Lock()
	defer r.admissionMu.Unlock()

	inProgress, err := r.checkAdmission(incidentIdempotencyKey(evt))
	if err != nil || inProgress {
		return err
	}
	err = r.processIncidentEvent(ctx, evt, true)
	if errors.Is(err, taskrun.ErrAdmissionBlocked) {
		return webhook.ErrTicketsAtCapacity
	}
	return err
}

func (r *Reconciler) reserveWebhookRun(ctx context.Context, tr *taskrun.TaskRun) error {
	claimed, err := r.claimTicketRun(ctx, tr)
	if err != nil {
		return err
	}
	if !claimed {
		return taskrun.ErrAdmissionBlocked
	}
	return nil
}

// checkAdmission decides whether the work tracked under idempotencyKey may
// be processed now. Work whose run is still in progress is reported as
// such and accepted: the caller must then return without processing it,
// rather than hand it to a second, state-dependent launch decision. If the
// run ended between this check and that decision, the work would be
// launched again without the recovery and capacity checks below.
// Otherwise the work is refused during job recovery or at capacity.
// The caller must hold admissionMu.
func (r *Reconciler) checkAdmission(idempotencyKey string) (inProgress bool, err error) {
	if r.runInProgress(idempotencyKey) {
		r.logger.Info("run already in progress, accepted without launching",
			"idempotency_key", idempotencyKey)
		return true, nil
	}
	// Recovery marks jobs unrecovered before clearing the pending flag.
	if r.shadowRecoveryPending.Load() || !r.jobsRecovered.Load() {
		return false, webhook.ErrTicketsNotReady
	}
	if active, limit := r.activeJobCount(), r.maxConcurrentJobs(); active >= limit {
		return false, fmt.Errorf("%w: %d of %d jobs active", webhook.ErrTicketsAtCapacity, active, limit)
	}
	return false, nil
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
			r.pendingFollowUps = append(r.pendingFollowUps, queue[i:]...)
			r.logger.InfoContext(ctx, "holding review follow-ups for a later poll",
				"held", len(r.pendingFollowUps),
				"active", active,
				"max", limit,
			)
			return
		}
		if _, deferred := r.processQueuedFollowUp(ctx, req); deferred {
			r.pendingFollowUps = append(r.pendingFollowUps, req)
		}
	}
}

// runInProgress reports whether the work tracked under idempotencyKey
// has an active run or a pending repository URL failure handback.
func (r *Reconciler) runInProgress(idempotencyKey string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if _, pending := r.repoURLHandbacks[idempotencyKey]; pending {
		return true
	}
	existing, ok := r.taskRuns[idempotencyKey]
	return ok && !existing.IsTerminal()
}

// ticketIdempotencyKey is the key a ticket's first run is tracked under.
func ticketIdempotencyKey(ticketID string) string {
	return ticketID + "-1"
}
