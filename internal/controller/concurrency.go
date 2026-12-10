package controller

import (
	"context"
	"fmt"
	"slices"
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
	r.mu.Lock()
	_, warned := r.missingConcurrencyKeyWarnings[ticket.ID]
	if key != "" {
		delete(r.missingConcurrencyKeyWarnings, ticket.ID)
	} else if !warned {
		if r.missingConcurrencyKeyWarnings == nil {
			r.missingConcurrencyKeyWarnings = make(map[string]struct{})
		}
		r.missingConcurrencyKeyWarnings[ticket.ID] = struct{}{}
	}
	r.mu.Unlock()
	if key == "" && !warned {
		r.logger.WarnContext(ctx, "ticket has no concurrency key", "ticket_id", ticket.ID, "custom_field", source.CustomField)
	}
	return key, key != ""
}

func (r *Reconciler) claimTicketRun(ctx context.Context, tr *taskrun.TaskRun) (bool, error) {
	r.claimMu.Lock()
	defer r.claimMu.Unlock()

	claimed, err := r.taskRunStore.Claim(ctx, tr, r.maxConcurrentJobs())
	if err != nil {
		return false, fmt.Errorf("admitting task run: %w", err)
	}
	if claimed {
		if r.launching == nil {
			r.launching = make(map[string]struct{})
		}
		r.launching[tr.ID] = struct{}{}
	}
	return claimed, nil
}

func (r *Reconciler) finishAdmission(tr *taskrun.TaskRun) {
	r.claimMu.Lock()
	defer r.claimMu.Unlock()
	delete(r.launching, tr.ID)
}

func (r *Reconciler) failUnlaunchedTicketClaim(ctx context.Context, tr *taskrun.TaskRun) {
	r.mu.Lock()
	if tr.JobName != "" || tr.PendingJobName != "" || tr.IsTerminal() {
		r.mu.Unlock()
		return
	}
	expireTicketClaim(tr)
	saved := *tr
	r.mu.Unlock()
	r.saveExpiredClaim(ctx, &saved)
}

func (r *Reconciler) saveExpiredClaim(ctx context.Context, tr *taskrun.TaskRun) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = r.saveTerminalRun(ctx, tr)
}

func expireTicketClaim(tr *taskrun.TaskRun) {
	tr.State = taskrun.StateFailed
	tr.RetryCount = tr.MaxRetries
	tr.ClearPendingJob()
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
	tr.TicketLabels = slices.Clone(ticket.Labels)
	tr.RepoURL = ticket.RepoURL
	tagTaskRun(tr, usecase.NameTicketing)
	r.applyContinuationConfig(tr)
	r.applyRetryConfig(tr)
	return tr
}
