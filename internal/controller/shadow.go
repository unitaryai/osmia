package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/metrics"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/usecase"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

const shadowJobLookupWindow = time.Minute

var errShadowJobCreatePending = errors.New("shadow job creation needs reconciliation")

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

// Use the persisted shadow policy for writes on an existing run.
func (r *Reconciler) ticketingForPolicy(shadow bool) ticketing.Backend {
	if shadow {
		return shadowTicketing{backend: r.ticketing, logger: r.logger}
	}
	return r.ticketing
}

type shadowStore interface {
	Exists(context.Context, string) (bool, error)
	Create(context.Context, *taskrun.TaskRun) (bool, error)
}

type shortcutShadowSource interface {
	WorkspaceID(context.Context) (string, error)
	GetTicket(context.Context, string) (ticketing.Ticket, error)
}

func (r *Reconciler) shadowRunID(ctx context.Context, provider string, ticket ticketing.Ticket) (string, error) {
	var scope, kind string
	var err error
	if provider == "shortcut" {
		source, ok := r.ticketing.(shortcutShadowSource)
		if !ok {
			return "", fmt.Errorf("shortcut shadow intake requires the configured shortcut backend")
		}
		scope, err = source.WorkspaceID(ctx)
	} else {
		scope, kind, err = shadowTicketScope(provider, ticket)
	}
	if err != nil {
		return "", err
	}
	identity := strings.Join([]string{provider, scope, kind, ticket.ID}, "\x00")
	hash := sha256.Sum256([]byte(identity))
	return fmt.Sprintf("shadow-%x", hash[:20]), nil
}

func shadowTicketScope(provider string, ticket ticketing.Ticket) (scope, kind string, err error) {
	link, _ := url.Parse(ticket.ExternalURL)
	switch provider {
	case "github", "gitlab":
		kind = "issue"
		delimiter := "/issues/"
		if provider == "gitlab" {
			delimiter = "/-/issues/"
			if ticket.TicketType == "merge_request" {
				kind, delimiter = "merge_request", "/-/merge_requests/"
			}
		}
		if link != nil && link.Host != "" {
			if project, _, found := strings.Cut(link.Path, delimiter); found {
				return canonicalProject(link.Host, project), kind, nil
			}
		}
		project, _ := url.Parse(ticket.RepoURL)
		if project != nil && project.Host != "" && strings.Trim(project.Path, "/") != "" {
			return canonicalProject(project.Host, project.Path), kind, nil
		}
	case "linear":
		if link != nil && link.Host != "" {
			workspace, _, _ := strings.Cut(strings.Trim(link.Path, "/"), "/")
			if workspace != "" {
				return strings.ToLower(workspace), "", nil
			}
		}
	default:
		return "", "", nil
	}
	return "", "", fmt.Errorf("shadow mode requires a project or workspace for %s ticket %q", provider, ticket.ID)
}

func canonicalProject(host, path string) string {
	return strings.TrimSuffix(strings.ToLower(host+strings.TrimRight(path, "/")), ".git")
}

func newShadowTaskRun(id string, ticket ticketing.Ticket, engineName string) (*taskrun.TaskRun, error) {
	tr := taskrun.New(id, id, ticket.ID, engineName)
	tr.Shadow = true
	tr.MaxRetries = 0
	tr.CurrentEngine = engineName
	if engineName != "" {
		tr.EngineAttempts = []string{engineName}
	}
	tr.TicketTitle, tr.TicketDescription, tr.RepoURL = ticket.Title, ticket.Description, ticket.RepoURL
	tr.TicketURL = ticket.ExternalURL
	tagTaskRun(tr, usecase.NameTicketing)
	if err := tr.Transition(taskrun.StateReserved); err != nil {
		return nil, err
	}
	return tr, nil
}

func recordIntakeFailure(ctx context.Context, store shadowStore, id string, ticket ticketing.Ticket, failure error) error {
	if store == nil {
		return failure
	}
	tr, err := newShadowTaskRun(id, ticket, "")
	if err != nil {
		return errors.Join(failure, err)
	}
	if err := tr.Transition(taskrun.StateFailed); err != nil {
		return errors.Join(failure, err)
	}
	tr.Result = &engine.TaskResult{Summary: failure.Error()}
	created, err := store.Create(ctx, tr)
	if err != nil {
		return fmt.Errorf("recording shadow intake failure (%w): %w", failure, err)
	}
	if !created {
		return nil
	}
	metrics.TaskRunsTotal.WithLabelValues(string(taskrun.StateFailed)).Inc()
	return failure
}

func ticketCacheKey(tr *taskrun.TaskRun) string {
	if tr.Shadow {
		return "\x00" + tr.IdempotencyKey
	}
	return tr.TicketID
}

func shadowNotificationTicket(ticket ticketing.Ticket) ticketing.Ticket {
	ticket.Title = "[Shadow run] " + ticket.Title
	return ticket
}

func (r *Reconciler) recordShadowLaunchFailure(ctx context.Context, tr *taskrun.TaskRun, launchErr error) {
	cleanupCtx, cancel := detachedCleanupContext(ctx)
	defer cancel()
	if err := r.failShadowLaunch(cleanupCtx, tr, launchErr.Error()); err != nil {
		r.shadowRecoveryPending.Store(true)
		r.logger.ErrorContext(ctx, "could not record shadow launch failure", "task_run_id", tr.ID, "error", err)
	}
}

func (r *Reconciler) failShadowLaunch(ctx context.Context, tr *taskrun.TaskRun, reason string) error {
	if err := tr.Transition(taskrun.StateFailed); err != nil {
		return err
	}
	tr.Result = &engine.TaskResult{Summary: reason}
	if err := r.taskRunStore.Save(ctx, tr); err != nil {
		return err
	}
	metrics.TaskRunsTotal.WithLabelValues(string(taskrun.StateFailed)).Inc()
	r.notifyShadowFailure(ctx, tr)
	return nil
}

func (r *Reconciler) restoreShadowJob(ctx context.Context, tr *taskrun.TaskRun) (restored, gone bool, err error) {
	r.mu.RLock()
	_, tracked := r.taskRuns[tr.IdempotencyKey]
	r.mu.RUnlock()
	if tracked {
		return false, false, nil
	}
	if tr.JobName == "" {
		// The Job name is persisted before any request to create the Job.
		return false, true, r.failShadowLaunch(ctx, tr, "shadow launch interrupted before dispatch")
	}
	job, err := r.k8sClient.BatchV1().Jobs(r.namespace).Get(ctx, tr.JobName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if tr.State == taskrun.StateReserved && time.Since(tr.UpdatedAt) < shadowJobLookupWindow {
			return false, false, fmt.Errorf("waiting to recover the shadow job")
		}
		return false, true, r.failShadowLaunch(ctx, tr, "shadow launch interrupted: job could not be recovered")
	}
	if err != nil {
		return false, false, err
	}
	if job.Labels[jobbuilder.LabelTaskRunID] != tr.ID {
		return false, true, r.failShadowLaunch(ctx, tr, "shadow launch interrupted: job belongs to a different task run")
	}
	if tr.State == taskrun.StateReserved {
		if err := tr.Transition(taskrun.StateRunning); err != nil {
			return false, false, err
		}
		if err := r.taskRunStore.Save(ctx, tr); err != nil {
			return false, false, err
		}
	}
	if !r.adoptTaskRun(tr) {
		return false, false, nil
	}
	metrics.ActiveJobs.Inc()
	if r.engineEmitsStream(tr.CurrentEngine) {
		r.startStreamReader(ctx, tr)
	}
	return true, false, nil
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
