package controller

import (
	"context"
	"strings"
	"time"

	"github.com/unitaryai/osmia/internal/metrics"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/usecase"
	"github.com/unitaryai/osmia/pkg/engine"
)

// incidentTaskRunIDPrefix is the TaskRun ID prefix ProcessIncidentEvent
// uses (see incident.go's trID construction). It is the only signal
// available for inferring the use case of a TaskRun persisted before
// TaskRun.UseCase existed.
const incidentTaskRunIDPrefix = "tr-incident-"

// useCaseFor returns the use-case name for tr: the persisted
// tr.UseCase field when set, or a legacy-inference fallback for TaskRuns
// persisted before that field existed. The fallback treats a TaskRun ID
// starting with "tr-incident-" as incident-triage and everything else as
// ticketing, mirroring ProcessIncidentEvent's and ProcessTicket's
// respective ID formats.
//
// This is a one-release shim, per
// docs/designs/use-case-abstraction.md section 4 and section 8: it
// should be removed once no unresolved TaskRun predating TaskRun.UseCase
// remains, at a documented release boundary. Review runs are always
// tagged, so they never reach the fallback.
func useCaseFor(tr *taskrun.TaskRun) string {
	if tr.UseCase != "" {
		return tr.UseCase
	}
	if strings.HasPrefix(tr.ID, incidentTaskRunIDPrefix) {
		return usecase.NameIncidentTriage
	}
	return usecase.NameTicketing
}

// hasTicketLifecycle reports whether tr's use case treats the run as work on
// a ticket once its Job ends (see usecase.Gates.TicketLifecycle). A run
// whose use case is not registered keeps the ticket lifecycle, which is how
// every run behaved before use cases could opt out of it.
func (r *Reconciler) hasTicketLifecycle(tr *taskrun.TaskRun) bool {
	if r.useCases == nil {
		return true
	}
	def, ok := r.useCases.Get(useCaseFor(tr))
	if !ok {
		return true
	}
	return def.Gates.TicketLifecycle
}

// finishSucceededRunWithoutTicket records the success of a run whose use
// case has no ticket lifecycle. It moves the run to Succeeded with its
// result, saves it and records the outcome, and nothing else: no ticket is
// marked complete, no notification is sent, no merge request is watched and
// no memory is extracted. The run's callback, if it has one, is sent by the
// reconcile loop like any other run's.
func (r *Reconciler) finishSucceededRunWithoutTicket(ctx context.Context, tr *taskrun.TaskRun) {
	r.mu.Lock()
	if err := tr.Transition(taskrun.StateSucceeded); err != nil {
		r.mu.Unlock()
		r.logger.ErrorContext(ctx, "failed to transition task run to succeeded",
			"task_run_id", tr.ID,
			"error", err,
		)
		return
	}
	result := completedResult(tr)
	tr.Result = &result
	r.mu.Unlock()

	r.saveTaskRunOrLog(ctx, tr)

	metrics.ActiveJobs.Dec()
	metrics.TaskRunsTotal.WithLabelValues(string(taskrun.StateSucceeded)).Inc()
	metrics.TaskRunDurationSeconds.WithLabelValues(tr.Engine).Observe(
		time.Since(tr.CreatedAt).Seconds(),
	)

	r.recordTaskOutcome(ctx, tr, true)
	r.cleanupHeartbeat(tr.ID)

	r.logger.InfoContext(ctx, "task run succeeded",
		"task_run_id", tr.ID,
		"use_case", useCaseFor(tr),
		"duration", time.Since(tr.CreatedAt),
	)
}

// applyRunSettings adapts cfg to tr on every launch path. It sets the model
// tr was launched with, when it chose one and engineName is the engine it
// was chosen for; another engine, such as a fallback, runs on its own
// default, since the model was only checked against the first.
func (r *Reconciler) applyRunSettings(cfg *engine.EngineConfig, tr *taskrun.TaskRun, engineName string) {
	if tr.Model != "" && engineName == tr.Engine {
		cfg.Model = tr.Model
	}
	// Slack is only used to report on a ticket. A run without a ticket
	// lifecycle, such as a review task, whose prompt its submitter wrote,
	// gets neither the bot token nor the channel.
	if !r.hasTicketLifecycle(tr) {
		delete(cfg.SecretKeyRefs, "SLACK_BOT_TOKEN")
		delete(cfg.Env, "SLACK_CHANNEL_ID")
	}
}
