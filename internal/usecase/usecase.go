// Package usecase defines the data-driven "use case" model described in
// docs/designs/use-case-abstraction.md: a Definition descriptor that
// captures the execution mode, gate configuration, and result handling
// that distinguish one dispatch pipeline shape (ticketing, incident
// triage, and future consumers) from another.
//
// This package currently implements only the subset of the design doc's
// section 4 model needed to register descriptors and tag TaskRuns with
// their use case: Gates, the ResultHandler interface, and a minimal
// Definition holding Name/ExecutionMode/Gates/Results/Callback. The
// execution-mode taxonomy itself lives in pkg/engine as
// engine.ExecutionMode, because engines branch on it when building prompts
// and execution specs. The only gate the controller consumes is
// Gates.TicketLifecycle, which decides whether a run's end touches a ticket;
// nothing consumes Results yet. Callback is the one result handler that is
// dispatched: the controller calls it for every run that carries a callback
// URL once the run has ended (see internal/callback). The
// function-valued hooks from the design doc's fuller Definition shape
// (IdempotencyKey, TaskRunID, BuildTask, ConfigureEngine) are not present
// here; they migrate into this package in a later PR alongside the
// dispatch changes that will actually call them. Until then,
// ProcessTicket and ProcessIncidentEvent keep building idempotency keys,
// TaskRun IDs, and engine.Task values themselves.
package usecase

import (
	"context"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
)

// Gates is a boolean set describing which optional pipeline steps a use
// case opts into. Every field defaults to false, so a new use case is
// gate-free unless it explicitly opts in.
type Gates struct {
	// ApprovalGates enables the pre-start/pre-merge human approval gates.
	ApprovalGates bool
	// CostEstimation enables predictive cost estimation and auto-rejection
	// of tasks whose estimate exceeds the configured budget.
	CostEstimation bool
	// EngineSelector enables the configured EngineSelector fallback chain,
	// rather than a single fixed engine.
	EngineSelector bool
	// GuardRails enables guard-rail validation before launch.
	GuardRails bool
	// MarkInProgress enables the ticketing.MarkInProgress call once a job
	// launches.
	MarkInProgress bool
	// MemoryQuery enables the episodic memory query that enriches the
	// prompt before launch.
	MemoryQuery bool
	// NotifyStart enables runNotifyStart / thread-ref injection.
	NotifyStart bool
	// RepoURLRequired enables repository-URL resolution (description
	// extraction, then interactive polling) before launch.
	RepoURLRequired bool
	// TicketLifecycle enables the steps that treat a run as work on a
	// ticket once its Job ends: the continuation prompt, the pre-merge
	// approval hold, the code-review gate, ticketing.MarkComplete and
	// MarkFailed, completion and failure notifications, review-comment
	// monitoring of the merge request it opened, and episodic-memory
	// extraction. A use case without it has no ticket: its run only
	// reaches its final state, and reports through its callback.
	TicketLifecycle bool
	// Tournament enables the competitive tournament coordinator when
	// enough engines are registered.
	Tournament bool
}

// ResultHandler dispatches completion and failure outcomes for a use
// case's TaskRuns. It is the shape of the result-handler taxonomy in
// section 6 of docs/designs/use-case-abstraction.md (open_mr,
// notify_only, comment_and_notify, callback). Only the callback handler
// is implemented and dispatched; handleJobComplete and handleJobFailed
// still call ticketing.MarkComplete/MarkFailed directly, for every use case
// with Gates.TicketLifecycle, rather than going through Definition.Results.
type ResultHandler interface {
	// OnSuccess runs when a use case's TaskRun completes successfully.
	OnSuccess(ctx context.Context, tr *taskrun.TaskRun, result *engine.TaskResult) error
	// OnFailure runs when a use case's TaskRun fails.
	OnFailure(ctx context.Context, tr *taskrun.TaskRun, reason string) error
}

// Definition describes one dispatch pipeline shape. It is a data-driven
// descriptor, not a Process() entry point: a future PR's shared
// controller pipeline will call hooks derived from it in a fixed order.
// Definition keeps to the fields in use today (Name, ExecutionMode,
// Gates, Callback, and the as-yet-unconsumed Results), rather than
// the fuller shape (with function-valued hooks) described in the design
// doc; see the package doc for what migrates here later.
type Definition struct {
	// Name is the use case's canonical identifier, used as the registry
	// key and as the value persisted in TaskRun.UseCase.
	Name string
	// ExecutionMode is the execution-mode taxonomy value for this use
	// case (see engine.ExecutionMode).
	ExecutionMode engine.ExecutionMode
	// Gates records which optional pipeline steps this use case opts
	// into.
	Gates Gates
	// Results is the result handler for this use case's TaskRuns. Not
	// yet consumed by any dispatch code; see the ResultHandler doc
	// comment.
	Results ResultHandler
	// Callback is the result handler for this use case's TaskRuns that
	// carry a callback URL. It runs once such a run has ended, whether it
	// succeeded or failed, in addition to the use case's own result
	// handling; it is never called for a run without a callback URL. Nil
	// means callbacks are not set up, and a run that asks for one is
	// recorded as not sent.
	Callback ResultHandler
}
