package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/usecase"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

type shadowTicketing struct {
	backend ticketing.Backend
	logger  *slog.Logger
}

var _ ticketing.Backend = shadowTicketing{}

func (s shadowTicketing) PollReadyTickets(ctx context.Context) ([]ticketing.Ticket, error) {
	return s.backend.PollReadyTickets(ctx)
}

func (s shadowTicketing) Name() string          { return s.backend.Name() }
func (s shadowTicketing) InterfaceVersion() int { return s.backend.InterfaceVersion() }

func (s shadowTicketing) MarkInProgress(ctx context.Context, ticketID string) error {
	return s.skipWrite(ctx, ticketID, "mark_in_progress")
}

func (s shadowTicketing) MarkComplete(ctx context.Context, ticketID string, _ engine.TaskResult) error {
	return s.skipWrite(ctx, ticketID, "mark_complete")
}

func (s shadowTicketing) MarkFailed(ctx context.Context, ticketID, _ string) error {
	return s.skipWrite(ctx, ticketID, "mark_failed")
}

func (s shadowTicketing) AddComment(ctx context.Context, ticketID, _ string) error {
	return s.skipWrite(ctx, ticketID, "add_comment")
}

func (s shadowTicketing) skipWrite(ctx context.Context, ticketID, operation string) error {
	s.logger.InfoContext(ctx, "shadow run skipped ticketing write", "ticket_id", ticketID, "operation", operation)
	return nil
}

// A shadow run retains its write policy if it is recovered with shadow mode disabled.
func (r *Reconciler) ticketingForRun(tr *taskrun.TaskRun) ticketing.Backend {
	if tr.Shadow && !r.config.Shadow && r.ticketing != nil {
		return shadowTicketing{backend: r.ticketing, logger: r.logger}
	}
	return r.ticketing
}

type shadowStore interface {
	Exists(context.Context, string) (bool, error)
	Create(context.Context, *taskrun.TaskRun) (bool, error)
}

func shadowRunID(ticket ticketing.Ticket) string {
	identity := ticket.ID
	// GitHub issue numbers and GitLab IIDs are scoped to a repository.
	if _, err := strconv.ParseUint(ticket.ID, 10, 64); err == nil {
		switch ticket.TicketType {
		case "issue", "merge_request":
			identity = strings.TrimRight(strings.ToLower(ticket.RepoURL), "/") + "#" + ticket.TicketType + "#" + ticket.ID
		}
	}
	hash := sha256.Sum256([]byte(identity))
	return fmt.Sprintf("shadow-%x", hash[:20])
}

func newShadowTaskRun(id string, ticket ticketing.Ticket, engineName string) (*taskrun.TaskRun, error) {
	tr := taskrun.New(id, id, ticket.ID, engineName)
	tr.Shadow = true
	tr.MaxRetries = 0
	tr.CurrentEngine = engineName
	tr.EngineAttempts = []string{engineName}
	tr.TicketTitle, tr.TicketDescription, tr.RepoURL = ticket.Title, ticket.Description, ticket.RepoURL
	tr.TicketURL = ticket.ExternalURL
	tagTaskRun(tr, usecase.NameTicketing)
	if err := tr.Transition(taskrun.StateRunning); err != nil {
		return nil, err
	}
	return tr, nil
}

func shadowNotificationTicket(ticket ticketing.Ticket) ticketing.Ticket {
	ticket.Title = "[Shadow run] " + ticket.Title
	return ticket
}

func (r *Reconciler) recordShadowLaunchFailure(ctx context.Context, tr *taskrun.TaskRun, launchErr error) {
	if err := tr.Transition(taskrun.StateFailed); err != nil {
		r.logger.ErrorContext(ctx, "could not record shadow launch failure", "task_run_id", tr.ID, "error", err)
		return
	}
	tr.Result = &engine.TaskResult{Summary: launchErr.Error()}
	cleanupCtx, cancel := detachedCleanupContext(ctx)
	defer cancel()
	r.saveTaskRunOrLog(cleanupCtx, tr)
	r.notifyShadowFailure(cleanupCtx, tr)
}

func (r *Reconciler) notifyShadowFailure(ctx context.Context, tr *taskrun.TaskRun) {
	ticket := shadowNotificationTicket(ticketing.Ticket{
		ID: tr.TicketID, Title: tr.TicketTitle, ExternalURL: tr.TicketURL,
	})
	result := *tr.Result
	result.Success = false
	for _, notifier := range r.notifiers {
		if err := notifier.NotifyComplete(ctx, ticket, result, tr.NotificationThreadRef); err != nil {
			r.logger.ErrorContext(ctx, "shadow failure notification failed", "ticket_id", tr.TicketID, "error", err)
		}
	}
	r.updateNotificationStatus(ctx, tr.NotificationThreadRef, fmt.Sprintf("❌ *Osmia failed:* %s", ticket.Title))
}

// readShadowTerminationResult collects results from engines without a structured log stream.
func (r *Reconciler) readShadowTerminationResult(ctx context.Context, tr *taskrun.TaskRun) {
	if !tr.Shadow || r.k8sClient == nil || tr.JobName == "" {
		return
	}
	r.mu.RLock()
	captured := tr.Result != nil
	r.mu.RUnlock()
	if captured {
		return
	}

	pods, err := r.k8sClient.CoreV1().Pods(r.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set{batchv1.JobNameLabel: tr.JobName}.String(),
	})
	if err != nil {
		r.logger.WarnContext(ctx, "could not read shadow job pods", "task_run_id", tr.ID, "error", err)
		return
	}

	for _, pod := range pods.Items {
		for _, container := range pod.Status.ContainerStatuses {
			terminated := container.State.Terminated
			if container.Name != "agent" || terminated == nil || terminated.Message == "" {
				continue
			}
			raw := json.RawMessage(bytes.TrimSpace([]byte(terminated.Message)))
			var result engine.TaskResult
			if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &result) != nil {
				r.logger.WarnContext(ctx, "invalid shadow result in pod termination message", "task_run_id", tr.ID)
				continue
			}
			result.RawResult = raw
			r.mu.Lock()
			if tr.Result == nil {
				tr.Result = &result
			}
			r.mu.Unlock()
			return
		}
	}
}
