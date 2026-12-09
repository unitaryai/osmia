// Package taskrun implements the TaskRun state machine, tracking the lifecycle
// of a single execution of a task from creation through completion.
package taskrun

import (
	"fmt"
	"time"

	"github.com/unitaryai/osmia/internal/workspacescan"
	"github.com/unitaryai/osmia/pkg/engine"
)

// State represents the current state of a TaskRun.
type State string

const (
	// StateQueued indicates the task is waiting to be executed.
	StateQueued State = "Queued"
	// StateLaunching indicates that a release Job may have been submitted.
	StateLaunching State = "Launching"

	// StateReserved indicates that shadow intake has reserved the task before launch.
	StateReserved State = "Reserved"
	// StateRunning indicates the task is actively being executed.
	StateRunning State = "Running"
	// StateNeedsHuman indicates the task requires human intervention.
	StateNeedsHuman State = "NeedsHuman"
	// StateSucceeded indicates the task completed successfully.
	StateSucceeded State = "Succeeded"
	// StateFailed indicates the task failed.
	StateFailed State = "Failed"
	// StateRetrying indicates the task is being retried after a failure.
	StateRetrying State = "Retrying"
	// StateTimedOut indicates the task exceeded its deadline.
	StateTimedOut State = "TimedOut"
)

// validTransitions defines the allowed state transitions for a TaskRun.
var validTransitions = map[State][]State{
	StateQueued:     {StateLaunching, StateRunning, StateNeedsHuman, StateReserved, StateFailed},
	StateReserved:   {StateRunning, StateFailed},
	StateLaunching:  {StateRunning, StateFailed},
	StateRunning:    {StateNeedsHuman, StateSucceeded, StateFailed, StateTimedOut},
	StateNeedsHuman: {StateRunning, StateRetrying, StateFailed},
	StateFailed:     {StateRetrying},
	// Retrying can also fail, when the retry or fallback Job cannot be
	// started.
	StateRetrying: {StateRunning, StateFailed},
}

// DiagnosisRecord stores the result of a causal failure diagnosis for a
// single retry attempt. It is defined here (rather than in the diagnosis
// package) to avoid import cycles, since the diagnosis package imports
// taskrun.
type DiagnosisRecord struct {
	Mode            string    `json:"mode"`
	Confidence      float64   `json:"confidence"`
	Evidence        []string  `json:"evidence"`
	Prescription    string    `json:"prescription"`
	SuggestedEngine string    `json:"suggested_engine,omitempty"`
	DiagnosedAt     time.Time `json:"diagnosed_at"`
}

// CallbackOutcome is where the callback for a run has got to.
type CallbackOutcome string

const (
	// CallbackPending means the callback has been taken on but its delivery
	// has not finished. A controller that starts and finds a run in this
	// state sends the callback again.
	CallbackPending CallbackOutcome = "pending"
	// CallbackDelivered means the receiver accepted the callback.
	CallbackDelivered CallbackOutcome = "delivered"
	// CallbackFailed means every delivery attempt failed.
	CallbackFailed CallbackOutcome = "failed"
	// CallbackNotSent means the callback was refused before any request was
	// made, for example because the URL is not allowed or no signing secret
	// is configured.
	CallbackNotSent CallbackOutcome = "not_sent"
)

// CallbackDelivery records the callback sent for a run that has ended.
type CallbackDelivery struct {
	// Status is the run status the callback reports, such as "succeeded".
	Status string `json:"status"`
	// Outcome is where the delivery has got to.
	Outcome CallbackOutcome `json:"outcome"`
	// Error explains a failed or unsent callback.
	Error string `json:"error,omitempty"`
	// UpdatedAt is when Outcome last changed.
	UpdatedAt time.Time `json:"updated_at"`
}

// TaskRun represents a single execution of a task, tracking its lifecycle
// from creation through completion.
type TaskRun struct {
	ID             string   `json:"id"`
	IdempotencyKey string   `json:"idempotency_key"`
	TicketID       string   `json:"ticket_id"`
	ConcurrencyKey string   `json:"concurrency_key,omitempty"`
	Claimed        bool     `json:"claimed,omitempty"`
	Shadow         bool     `json:"shadow,omitempty"`
	Engine         string   `json:"engine"`
	CurrentEngine  string   `json:"current_engine"`
	EngineAttempts []string `json:"engine_attempts,omitempty"`
	// EngineChain is the ordered list of engines this run may fall back
	// through, chosen when the ticket was processed. It is persisted so that
	// a run re-adopted after a controller restart can still fall back.
	EngineChain []string           `json:"engine_chain,omitempty"`
	State       State              `json:"state"`
	JobName     string             `json:"job_name,omitempty"`
	CreatedAt   time.Time          `json:"created_at"`
	UpdatedAt   time.Time          `json:"updated_at"`
	Result      *engine.TaskResult `json:"result,omitempty"`
	// PendingJobName identifies a submitted Job whose launch is not yet confirmed.
	PendingJobName string `json:"pending_job_name,omitempty"`
	// PendingMarkInProgress records a ticket update still due after adopting a Job.
	PendingMarkInProgress bool `json:"pending_mark_in_progress,omitempty"`
	// PendingStartComment limits the pending progress update to the comment.
	PendingStartComment bool `json:"pending_start_comment,omitempty"`
	// PendingMissingJobReport records a failure update still due after releasing the claim.
	PendingMissingJobReport bool `json:"pending_missing_job_report,omitempty"`
	// JobCreateDeadline anchors the wait for an unconfirmed Job.
	JobCreateDeadline time.Time `json:"job_create_deadline,omitzero"`
	// WatchdogTerminationReason records why the current Job is being deleted.
	WatchdogTerminationReason string `json:"watchdog_termination_reason,omitempty"`
	// Cancelled records that the run's submitter cancelled it. A cancelled
	// run is Failed with no attempts left, and sends no callback.
	Cancelled bool `json:"cancelled,omitempty"`
	// ResultEngine is the engine that reported the merge request retained on this run.
	ResultEngine string `json:"result_engine,omitempty"`
	// MergeRequestEngines retains the first reporter for each MR across attempts.
	MergeRequestEngines map[string]string `json:"merge_request_engines,omitempty"`
	// PriorBranchName and PriorMergeRequestURL are the branch and merge
	// request an earlier attempt of this run reported. Result is cleared
	// whenever a new attempt starts, so these keep them for later attempts,
	// which push to the same branch instead of opening a second request.
	PriorBranchName           string            `json:"prior_branch_name,omitempty"`
	PriorMergeRequestURL      string            `json:"prior_merge_request_url,omitempty"`
	HumanQuestion             string            `json:"human_question,omitempty"`
	RetryCount                int               `json:"retry_count"`
	MaxRetries                int               `json:"max_retries"`
	HeartbeatAt               *time.Time        `json:"heartbeat_at,omitempty"`
	HeartbeatTTLSeconds       int               `json:"heartbeat_ttl_seconds"`
	TokensConsumed            int               `json:"tokens_consumed"`
	FilesChanged              int               `json:"files_changed"`
	ToolCallsTotal            int               `json:"tool_calls_total"`
	LastToolName              string            `json:"last_tool_name,omitempty"`
	ConsecutiveIdenticalTools int               `json:"consecutive_identical_tools"`
	CostUSD                   float64           `json:"cost_usd"`
	DiagnosisHistory          []DiagnosisRecord `json:"diagnosis_history,omitempty"`
	TournamentID              string            `json:"tournament_id,omitempty"`
	CandidateIndex            int               `json:"candidate_index,omitempty"`
	TournamentState           string            `json:"tournament_state,omitempty"`

	// ApprovalGateType records which approval gate this TaskRun is held at
	// ("pre_start", "pre_merge", or "continuation"), used by ResolveApproval
	// to dispatch the correct resolution logic.
	ApprovalGateType string `json:"approval_gate_type,omitempty"`

	// SessionID is the Claude Code session ID assigned to the first job for
	// this TaskRun. Populated on first launch when session persistence is
	// enabled, and passed to retry jobs via Task.SessionID so the agent can
	// resume the conversation with --resume.
	SessionID string `json:"session_id,omitempty"`

	// ContinuationCount is the number of times the user has approved a
	// continuation for this TaskRun after turn exhaustion.
	ContinuationCount int `json:"continuation_count,omitempty"`
	// MaxContinuations is the maximum number of user-approved continuations
	// permitted for this TaskRun. Set at creation from config.
	MaxContinuations int `json:"max_continuations,omitempty"`
	// ConfiguredMaxTurns records the --max-turns value at job launch so that
	// handleJobComplete can detect turn exhaustion by comparing ToolCallsTotal.
	ConfiguredMaxTurns int `json:"configured_max_turns,omitempty"`

	// NotificationThreadRef holds the Slack message timestamp (or equivalent
	// for other backends) returned by NotifyStart. Subsequent notifications
	// for this TaskRun are posted as replies in that thread so all messages
	// for a task are visually grouped.
	NotificationThreadRef string `json:"notification_thread_ref,omitempty"`

	// Review follow-up fields — populated for TaskRuns created in response
	// to review comments on a PR/MR opened by a previous Osmia task.

	// ParentTicketID is the original ticket ID. When set, handleJobComplete
	// posts a comment on this ticket rather than calling MarkComplete.
	ParentTicketID string `json:"parent_ticket_id,omitempty"`
	// ReviewCommentID is the comment ID to reply to on the original PR/MR
	// once the follow-up job completes.
	ReviewCommentID string `json:"review_comment_id,omitempty"`
	// ReviewThreadID is the discussion thread ID to resolve on completion.
	ReviewThreadID string `json:"review_thread_id,omitempty"`
	// ReviewPRURL is the PR/MR URL used for SCM reply and thread resolution.
	ReviewPRURL string `json:"review_pr_url,omitempty"`
	// ReviewFeedbackIDs records every comment delivered, independently of reply settings.
	ReviewFeedbackIDs []string `json:"review_feedback_ids,omitempty"`
	// ReviewPipelineID identifies any failed pipeline delivered with the run.
	ReviewPipelineID string `json:"review_pipeline_id,omitempty"`
	// ReviewSubmissionStarted marks a claim that may have reached Kubernetes.
	ReviewSubmissionStarted bool `json:"review_submission_started,omitempty"`
	// ReviewLaunchDeadline bounds a revision claim's Kubernetes submission.
	ReviewLaunchDeadline *time.Time `json:"review_launch_deadline,omitempty"`
	// ReviewLaunchedAt is when Osmia confirmed Kubernetes accepted the Job.
	ReviewLaunchedAt *time.Time `json:"review_launched_at,omitempty"`
	// ReviewClaimReleased marks a claim abandoned before any Job could start.
	ReviewClaimReleased bool `json:"review_claim_released,omitempty"`
	// ReviewBudgetExhausted marks the run that spent the remaining revision budget.
	ReviewBudgetExhausted bool `json:"review_budget_exhausted,omitempty"`

	// MergeRelease records the merged request that triggered this release.
	MergeRelease *MergeRelease `json:"merge_release,omitempty"`
	// MergeReleaseWatch records whether the originating request was registered for release.
	MergeReleaseWatch MergeReleaseWatch `json:"merge_release_watch,omitempty"`
	// VerifiedMergeRequest identifies the open SCM request verified at completion.
	VerifiedMergeRequest *VerifiedMergeRequest `json:"verified_merge_request,omitempty"`
	// ObservedMerge keeps a verified merge queued while its watch is pending.
	ObservedMerge *ObservedMerge `json:"observed_merge,omitempty"`
	// MergeVerificationURL holds the current attempt's request until verification finishes.
	MergeVerificationURL string `json:"merge_verification_url,omitempty"`
	// AttemptStartedAt is the start time of the container that produced Result.
	AttemptStartedAt *time.Time `json:"attempt_started_at,omitempty"`
	// AttemptFinishedAt is the termination time of that container.
	AttemptFinishedAt *time.Time `json:"attempt_finished_at,omitempty"`
	// AttemptPodUID identifies the pod that produced Result.
	AttemptPodUID string `json:"attempt_pod_uid,omitempty"`
	// CommentPending is the ticket comment still awaiting delivery.
	CommentPending        string     `json:"comment_pending,omitempty"`
	CommentReleaseKey     string     `json:"comment_release_key,omitempty"`
	CommentOnMergeRequest bool       `json:"comment_on_merge_request,omitempty"`
	CommentAttempts       int        `json:"comment_attempts,omitempty"`
	CommentNextAttemptAt  *time.Time `json:"comment_next_attempt_at,omitempty"`

	// TicketTitle, TicketURL, TicketDescription, RepoURL and TicketLabels record the
	// ticket this run was launched for. The review poller needs them to
	// follow up on the PR/MR the run opens, and retries, engine fallbacks and
	// continuations give them to the engine again. The only other copy is the
	// controller's in-memory ticket cache, which a restart empties.
	// Persisting them here lets both carry on after a restart. TaskRuns
	// persisted before TicketLabels existed load with no labels.
	TicketTitle       string   `json:"ticket_title,omitempty"`
	TicketURL         string   `json:"ticket_url,omitempty"`
	TicketDescription string   `json:"ticket_description,omitempty"`
	RepoURL           string   `json:"repo_url,omitempty"`
	TicketLabels      []string `json:"ticket_labels,omitempty"`

	// ExecutionMode and CheckoutRef record the engine.Task fields of the
	// same names that this run was launched with. Retries, engine fallbacks
	// and continuations rebuild the task from the ticket, which does not
	// carry them, so they are read back from here; without them a read_only
	// run would be retried as clone_push_mr. A run held before its first
	// launch, for example at pre-start approval, must have them set by
	// whoever creates it. Empty means the mode was not chosen explicitly and
	// is inferred from the repository URL, which is also how TaskRuns
	// persisted before these fields existed behave.
	ExecutionMode engine.ExecutionMode `json:"execution_mode,omitempty"`
	CheckoutRef   string               `json:"checkout_ref,omitempty"`
	// BaseRef records engine.Task.BaseRef, so that every attempt writes
	// the same review diff.
	BaseRef string `json:"base_ref,omitempty"`

	// CallbackURL records the engine.Task field of the same name: where the
	// run's result is posted once the run has ended. It is recorded with the
	// execution mode, for the same reason, so that every attempt and a
	// controller restart keep it. Empty means the run sends no callback,
	// which is also how TaskRuns persisted before this field existed behave.
	CallbackURL string `json:"callback_url,omitempty"`
	// ContextRepos records the engine.Task field of the same name: the
	// repositories mounted read-only for the agent. It is recorded for the
	// same reason as CallbackURL. Empty means none.
	ContextRepos []engine.ContextRepo `json:"context_repos,omitempty"`
	// WorkspaceScan is the report of the workspace scan of a read_only
	// run's latest attempt: the files withheld from its agent and the lines
	// flagged as aimed at the reviewer. Nil until an attempt's Job ends.
	WorkspaceScan *workspacescan.Report `json:"workspace_scan,omitempty"`
	// Model records the model the run was launched with when its task chose
	// one, so that retries and continuations on the same engine run on it
	// too. Empty means the engine's own default.
	Model string `json:"model,omitempty"`
	// Callback records the callback for this run once the controller has
	// taken it on. It is nil until the run ends, and its presence is what
	// stops a second callback for the same run.
	Callback *CallbackDelivery `json:"callback,omitempty"`
	// FailureReason is why the run failed, recorded when its last attempt
	// fails. Empty for runs that succeeded, or that failed before a Job ran.
	FailureReason string `json:"failure_reason,omitempty"`
	// DeadlineExceeded reports that the latest attempt's Job was stopped at
	// its active deadline. A new attempt clears it.
	DeadlineExceeded bool `json:"deadline_exceeded,omitempty"`

	// UseCase records which registered internal/usecase Definition this
	// TaskRun belongs to (for example "ticketing" or "incident-triage"),
	// set at creation time. TaskRuns persisted before this field existed
	// leave it empty; callers should use a legacy-inference fallback
	// (based on the TaskRun ID shape) rather than treating an empty value
	// as an error. See docs/designs/use-case-abstraction.md section 4.
	UseCase string `json:"use_case,omitempty"`

	// TenantID scopes this TaskRun's episodic-memory reads and writes.
	// Facts extracted from the run are written under it, and the memory
	// query for a later run filters on it, so one flow's learned heuristics
	// cannot surface in another's prompt.
	//
	// Partitioning is per use case rather than per deployment, so it still
	// holds if the ticketing-only and incident-triage deployments are ever
	// consolidated into one binary hosting both flows. Empty means
	// untenanted: a query with no tenant matches every fact regardless of
	// tenant, which is what TaskRuns persisted before this field existed
	// fall back to.
	TenantID string `json:"tenant_id,omitempty"`
}

// MergeRelease is the SCM identity of a release TaskRun.
type MergeRelease struct {
	SHA                 string               `json:"sha"`
	OriginID            string               `json:"origin_id"`
	ClaimedAt           time.Time            `json:"claimed_at"`
	Request             VerifiedMergeRequest `json:"request"`
	MergedAt            time.Time            `json:"merged_at"`
	JobFinalizerPending bool                 `json:"job_finalizer_pending"`
}

// VerifiedMergeRequest is the identity and target of a request watched for release.
type VerifiedMergeRequest struct {
	URL          string `json:"url"`
	Backend      string `json:"backend"`
	Instance     string `json:"instance"`
	ProjectID    int64  `json:"project_id"`
	Number       int    `json:"number"`
	TargetBranch string `json:"target_branch"`
}

// MergeReleaseWatch is the persisted registration state of an originating task.
type MergeReleaseWatch string

const (
	// MergeReleasePending marks a request registered for release.
	MergeReleasePending MergeReleaseWatch = "pending"
	// MergeReleaseClosed marks a request whose watch has ended.
	MergeReleaseClosed MergeReleaseWatch = "closed"
)

// Tenant identifiers partition episodic memory per use case. They mirror the
// registered internal/usecase Definition names, but are declared here rather
// than imported so that internal/memory can scope facts without depending on
// the use-case registry.
const (
	// TenantTicketing scopes memory to the ticket-to-merge-request flow.
	TenantTicketing = "ticketing"
	// TenantIncidentTriage scopes memory to the incident triage flow.
	TenantIncidentTriage = "incident-triage"
	// TenantReview scopes memory to the review task flow, which neither
	// queries nor feeds memory today.
	TenantReview = "review"
)

// New creates a new TaskRun in the Queued state with the given parameters.
func New(id, idempotencyKey, ticketID, engineName string) *TaskRun {
	now := time.Now()
	return &TaskRun{
		ID:                  id,
		IdempotencyKey:      idempotencyKey,
		TicketID:            ticketID,
		Engine:              engineName,
		State:               StateQueued,
		CreatedAt:           now,
		UpdatedAt:           now,
		MaxRetries:          1,
		HeartbeatTTLSeconds: 300,
	}
}

// ClearPendingJob removes the launch record after the Job is confirmed or abandoned.
func (tr *TaskRun) ClearPendingJob() {
	tr.PendingJobName = ""
	tr.JobCreateDeadline = time.Time{}
}

// Transition attempts to move the TaskRun to the given target state.
// It returns an error if the transition is not valid.
func (tr *TaskRun) Transition(target State) error {
	if tr.State == StateNeedsHuman && target == StateSucceeded && tr.ApprovalGateType == "pre_merge" {
		tr.State, tr.UpdatedAt = target, time.Now()
		return nil
	}
	allowed, ok := validTransitions[tr.State]
	if !ok {
		return fmt.Errorf("no transitions defined from state %q", tr.State)
	}

	for _, s := range allowed {
		if s == target {
			tr.State = target
			tr.UpdatedAt = time.Now()
			return nil
		}
	}

	return fmt.Errorf("invalid transition from %q to %q", tr.State, target)
}

// IsTerminal returns true if the TaskRun is in a terminal state
// (Succeeded, Failed with no retries remaining, or TimedOut).
func (tr *TaskRun) IsTerminal() bool {
	switch tr.State {
	case StateSucceeded, StateTimedOut:
		return true
	case StateFailed:
		return tr.RetryCount >= tr.MaxRetries
	default:
		return false
	}
}

// IsStale returns true if the TaskRun has not received a heartbeat
// within the configured TTL.
func (tr *TaskRun) IsStale() bool {
	if tr.HeartbeatAt == nil {
		return false
	}
	ttl := time.Duration(tr.HeartbeatTTLSeconds) * time.Second
	return time.Since(*tr.HeartbeatAt) > ttl
}
