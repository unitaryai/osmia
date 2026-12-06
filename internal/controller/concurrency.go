package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/usecase"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

func (r *Reconciler) concurrencyKey(ctx context.Context, ticket ticketing.Ticket) (string, bool) {
	source := r.config.Concurrency.KeyFrom
	if source == nil {
		return "", true
	}
	key := strings.TrimSpace(ticket.CustomFields[source.CustomField])
	if key == "" {
		r.logger.WarnContext(ctx, "ticket has no concurrency key", "ticket_id", ticket.ID, "custom_field", source.CustomField)
		return "", false
	}
	return key, true
}

func (r *Reconciler) maxConcurrentJobs() int {
	if limit := r.config.GuardRails.MaxConcurrentJobs; limit > 0 {
		return limit
	}
	return 5
}

func (r *Reconciler) claimTicketRun(ctx context.Context, tr *taskrun.TaskRun) (bool, error) {
	r.admissionMu.Lock()
	defer r.admissionMu.Unlock()

	claimed, err := r.taskRunStore.Claim(ctx, tr, r.maxConcurrentJobs())
	if err != nil {
		return false, fmt.Errorf("admitting task run: %w", err)
	}
	if claimed {
		r.recordAdmission(tr)
	}
	return claimed, nil
}

func (r *Reconciler) recordAdmission(tr *taskrun.TaskRun) {
	if r.launching == nil {
		r.launching = make(map[string]struct{})
	}
	r.launching[tr.ID] = struct{}{}
}

func (r *Reconciler) finishAdmission(tr *taskrun.TaskRun) {
	r.admissionMu.Lock()
	defer r.admissionMu.Unlock()
	delete(r.launching, tr.ID)
}

func (r *Reconciler) failTicketClaim(ctx context.Context, tr *taskrun.TaskRun) {
	expireTicketClaim(tr)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = r.saveTerminalRun(ctx, tr)
}

func expireTicketClaim(tr *taskrun.TaskRun) {
	tr.State = taskrun.StateFailed
	tr.RetryCount = tr.MaxRetries
	tr.PendingJobName = ""
	tr.JobCreateAttemptedAt = time.Time{}
	tr.UpdatedAt = time.Now()
}

func (r *Reconciler) newTicketRun(ticket ticketing.Ticket, idempotencyKey string, engineChain []string, key string) *taskrun.TaskRun {
	engineName := engineChain[0]
	tr := taskrun.New(fmt.Sprintf("tr-%s-%d", ticket.ID, time.Now().UnixNano()), idempotencyKey, ticket.ID, engineName)
	tr.CurrentEngine = engineName
	tr.EngineAttempts = []string{engineName}
	tr.EngineChain = engineChain
	tr.ConcurrencyKey = key
	tr.TicketTitle = ticket.Title
	tr.TicketDescription = ticket.Description
	tr.RepoURL = ticket.RepoURL
	tagTaskRun(tr, usecase.NameTicketing)
	r.applyContinuationConfig(tr)
	return tr
}
