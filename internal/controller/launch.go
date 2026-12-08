package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/metrics"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
)

// launchSpec captures the inputs that genuinely differ between
// ProcessTicket and ProcessIncidentEvent for the launch tail that
// launchTaskRun runs. Everything upstream of the tail — gates,
// repo-URL resolution, engine selection, memory queries, and per-flow
// EngineConfig overrides — is built by the caller and handed in
// already formed; launchTaskRun does not re-derive any of it.
type launchSpec struct {
	// TaskRun is the persisted TaskRun for this launch.
	TaskRun *taskrun.TaskRun

	// IdempotencyKey is the map key under r.taskRuns / r.engineChains.
	IdempotencyKey string

	// EngineName is the resolved engine name that will run this task,
	// used for jobBuilder.Build, the engineChains bookkeeping, the
	// engineEmitsStream gate, and log fields.
	EngineName string

	// Engine is the resolved engine.ExecutionEngine instance for
	// EngineName. ProcessTicket and ProcessIncidentEvent already
	// resolve and validate it earlier in their own flows, so
	// launchTaskRun does not repeat that lookup.
	Engine engine.ExecutionEngine

	// EngineChain is the full fallback chain recorded against
	// IdempotencyKey in r.engineChains. Ticketing records the real,
	// possibly multi-engine chain returned by EngineSelector; incident
	// triage has no fallback selector and records a single-engine
	// chain of just EngineName.
	EngineChain []string

	// Task is the fully-built engine.Task, including TaskRunID already
	// set to TaskRun.ID.
	Task engine.Task

	// EngineConfig is the fully-built, per-flow-overridden engine
	// config.
	EngineConfig engine.EngineConfig

	// OnLaunched runs after recording metrics and before starting the stream reader.
	// Ticketing supplies a closure that calls MarkInProgress and logs
	// (but does not return) any error; incident triage has no
	// equivalent step and leaves this nil.
	OnLaunched func(ctx context.Context)

	// LogMessage and LogFields describe the per-flow "job created" log
	// line emitted at the end of the tail. LogFields supplies the
	// divergent leading fields (for example ticket_id, or incident_id
	// plus event_type); launchTaskRun appends the shared
	// engine/job/task_run_id fields after them.
	LogMessage string
	LogFields  []any
}

// newLaunchTaskRun constructs a new TaskRun for either flow's initial
// dispatch — wiring CurrentEngine, EngineAttempts, UseCase, and
// continuation config — and persists it immediately, before any
// flow-specific gate (for example ticketing's pre-start approval gate) or
// per-flow EngineConfig override runs. Save failures are logged, not
// returned, matching both flows' original behaviour: a task run that
// fails to save here is still launched.
//
// useCase is the registered internal/usecase Definition name for this
// flow (usecase.NameTicketing or usecase.NameIncidentTriage). Tagging
// happens here, at creation, rather than in launchTaskRun, so that a
// TaskRun held at a pre-launch gate (for example ticketing's pre-start
// approval gate) is still tagged even if it never reaches launchTaskRun
// on this call.
func (r *Reconciler) newLaunchTaskRun(ctx context.Context, id, idempotencyKey, ticketID, engineName, useCase string) *taskrun.TaskRun {
	tr := taskrun.New(id, idempotencyKey, ticketID, engineName)
	tr.CurrentEngine = engineName
	tr.EngineAttempts = []string{engineName}
	tagTaskRun(tr, useCase)
	r.applyContinuationConfig(tr)

	r.saveTaskRunOrLog(ctx, tr)

	return tr
}

// tagTaskRun stamps the use case and its episodic-memory tenant onto a
// TaskRun.
//
// The two fields track each other one-for-one today but stay separate,
// because they answer different questions: UseCase selects behaviour, while
// TenantID scopes stored knowledge, and a future use case could reasonably
// want its own behaviour while sharing another's memory. Keeping the mapping
// in one function means the pair cannot be set inconsistently.
//
// Most TaskRuns get this via newLaunchTaskRun. The ones that do not are the
// paths that build a TaskRun directly rather than going through the shared
// launch pipeline: review follow-ups, tournament candidates, the tournament
// judge, and the repo-URL poll. They must call this themselves. An untagged
// TaskRun writes its extracted facts under no tenant, where a later tenanted
// query cannot see them, and nothing fails at the time.
func tagTaskRun(tr *taskrun.TaskRun, useCase string) {
	tr.UseCase = useCase
	tr.TenantID = useCase
}

// saveTaskRunOrLog persists tr to the task run store, logging (but not
// returning) any error. Both the initial save in newLaunchTaskRun and
// the re-save in launchTaskRun, after the TaskRun transitions to
// Running, use this so a store failure never aborts a launch that has
// already created a Kubernetes Job.
func (r *Reconciler) saveTaskRunOrLog(ctx context.Context, tr *taskrun.TaskRun) {
	if err := r.taskRunStore.Save(ctx, tr); err != nil {
		r.logger.ErrorContext(ctx, "failed to save task run to store",
			"task_run_id", tr.ID,
			"error", err,
		)
	}
}

func (r *Reconciler) buildLaunchExecutionSpec(spec launchSpec) (*engine.ExecutionSpec, error) {
	if !spec.TaskRun.Shadow || spec.EngineName != command.Name {
		return spec.Engine.BuildExecutionSpec(spec.Task, spec.EngineConfig)
	}
	cfg := r.config.Engines.Command
	if cfg == nil || len(cfg.ShadowCommand) == 0 {
		return nil, fmt.Errorf("command engine requires shadow_command in shadow mode")
	}

	// The engine only accepts live tasks so the controller must authorise shadow argv.
	task := spec.Task
	task.Shadow = false
	execSpec, err := spec.Engine.BuildExecutionSpec(task, spec.EngineConfig)
	if err != nil {
		return nil, err
	}
	execSpec.Command = slices.Clone(cfg.ShadowCommand)
	execSpec.Env[command.ShadowEnv] = "true"
	return execSpec, nil
}

// launchTaskRun runs the task-launch tail shared by ProcessTicket and
// ProcessIncidentEvent: build the execution spec, prepare session storage,
// create the Kubernetes Job, transition the TaskRun to Running, record and
// persist it, update metrics, run any flow-specific post-launch hook, start
// the stream reader if the engine emits one, and log completion.
//
// Everything before this point in either flow — gates, repo-URL
// resolution, engine selection, memory queries, per-flow EngineConfig
// overrides — has already run by the time a caller builds a
// launchSpec; spec.Task and spec.EngineConfig arrive fully formed.
func (r *Reconciler) launchTaskRun(ctx context.Context, spec launchSpec) (*taskrun.TaskRun, error) {
	tr := spec.TaskRun
	recordTaskOnRun(tr, spec.Task)

	execSpec, err := r.buildLaunchExecutionSpec(spec)
	if err != nil {
		if !tr.Shadow {
			r.failRepositorySecretLaunch(ctx, tr, err)
		}
		return nil, fmt.Errorf("building execution spec: %w", err)
	}

	if tr.Shadow {
		if err := r.restrictShadowCredentials(spec.Task, spec.EngineName, execSpec); err != nil {
			return nil, err
		}
		execSpec.Shadow = true
	}

	if err := r.prepareSession(ctx, tr.ID); err != nil {
		return nil, fmt.Errorf("preparing session storage: %w", err)
	}

	// Command credentials come from installation configuration.
	var secretPlan *taskSecrets
	// Task-scoped secrets are resolved after the engine has built its spec,
	// so that a task cannot shadow an environment variable the engine sets
	// for itself. Resolution is fail-closed: a policy violation aborts the
	// launch rather than starting the agent without the secret.
	if spec.EngineName != command.Name {
		secretPlan, err = r.resolveTaskSecrets(ctx, spec.Task)
		if err != nil {
			return nil, err
		}
	}
	if err := r.createTaskSecret(ctx, tr.ID, spec.EngineName, secretPlan); err != nil {
		return nil, err
	}
	if err := applyTaskSecrets(execSpec, secretPlan, taskSecretName(tr.ID)); err != nil {
		r.discardTaskSecret(ctx, tr.ID, secretPlan)
		return nil, err
	}

	if r.jobBuilder == nil {
		r.discardTaskSecret(ctx, tr.ID, secretPlan)
		return nil, fmt.Errorf("no job builder configured")
	}

	job, err := r.jobBuilder.Build(tr.ID, spec.EngineName, execSpec)
	if err != nil {
		r.discardTaskSecret(ctx, tr.ID, secretPlan)
		return nil, fmt.Errorf("building k8s job: %w", err)
	}

	if tr.Shadow {
		if job.Labels == nil {
			job.Labels = make(map[string]string)
		}
		job.Labels[jobbuilder.LabelTaskRunID] = tr.ID
		automount := false
		job.Spec.Template.Spec.AutomountServiceAccountToken = &automount
		tr.JobName = job.Name
		tr.EngineChain = spec.EngineChain
		tr.UpdatedAt = time.Now()
		if err := r.taskRunStore.Save(ctx, tr); err != nil {
			r.discardTaskSecret(ctx, tr.ID, secretPlan)
			return nil, fmt.Errorf("recording shadow job before creation: %w", err)
		}
	}

	if r.k8sClient != nil {
		created, err := r.createInitialJob(ctx, tr, job)
		if err != nil {
			if tr.Shadow && !apierrors.IsInvalid(err) && !apierrors.IsForbidden(err) && !apierrors.IsUnauthorized(err) {
				return nil, fmt.Errorf("%w: %w", errShadowJobCreatePending, err)
			}
			if tr.PendingJobName == "" {
				r.discardTaskSecret(ctx, tr.ID, secretPlan)
			}
			return nil, err
		}
		// Hand ownership of the ephemeral secret to the Job so that
		// Kubernetes garbage-collects it alongside the run. An orphaned
		// secret is untidy, not fatal, so this only logs on failure.
		if err := r.adoptTaskSecret(ctx, tr.ID, created, secretPlan); err != nil {
			r.logger.WarnContext(ctx, "failed to set job as owner of task secret",
				"task_run_id", tr.ID,
				"error", err,
			)
		}
	}

	if err := tr.Transition(taskrun.StateRunning); err != nil {
		return nil, fmt.Errorf("transitioning task run: %w", err)
	}
	tr.JobName = job.Name
	tr.EngineChain = spec.EngineChain
	format, emitsStream := r.streamFormatFor(spec.EngineName)
	needsFinalResult := emitsStream && format.FinalResult

	// Persist before admitting the Job to completion checks or capturing its result.
	if tr.Shadow {
		if err := r.taskRunStore.Save(ctx, tr); err != nil {
			return nil, fmt.Errorf("%w: recording dispatched shadow job: %w", errShadowJobCreatePending, err)
		}
	} else {
		r.saveTaskRunOrLog(ctx, tr)
	}

	r.mu.Lock()
	r.trackRun(spec.IdempotencyKey, tr)
	r.engineChains[spec.IdempotencyKey] = spec.EngineChain
	if needsFinalResult {
		r.startStreamReaderLocked(tr, format)
	}
	r.mu.Unlock()

	metrics.ActiveJobs.Inc()
	metrics.TaskRunsTotal.WithLabelValues(string(taskrun.StateRunning)).Inc()

	if spec.OnLaunched != nil {
		spec.OnLaunched(ctx)
	}

	if emitsStream && !needsFinalResult {
		r.startStreamReader(ctx, tr)
	}

	fields := make([]any, 0, len(spec.LogFields)+6)
	fields = append(fields, spec.LogFields...)
	fields = append(fields, "engine", spec.EngineName, "job", job.Name, "task_run_id", tr.ID)
	r.logger.InfoContext(ctx, spec.LogMessage, fields...)

	return tr, nil
}

// createInitialJob submits an initial Job, preserving any story claim
// while the cluster's response is uncertain.
func (r *Reconciler) createInitialJob(ctx context.Context, tr *taskrun.TaskRun, job *batchv1.Job) (*batchv1.Job, error) {
	if !tr.Claimed {
		tr = nil
	}
	return r.createJob(ctx, tr, job)
}

const (
	jobCreateTimeout = 30 * time.Second
	jobLookupTimeout = 5 * time.Second
)

// Start settling at the client deadline so the wait exceeds kube-apiserver's default 60-second request timeout.
const jobCreateSettleWindow = 2 * time.Minute

// createJob records the attempt for tracked launches before sending the create.
func (r *Reconciler) createJob(ctx context.Context, tr *taskrun.TaskRun, job *batchv1.Job) (*batchv1.Job, error) {
	if r.k8sClient == nil {
		return job, nil
	}
	createCtx, cancelCreate := context.WithTimeout(ctx, jobCreateTimeout)
	defer cancelCreate()
	deadline, _ := createCtx.Deadline()
	if tr != nil {
		r.mu.RLock()
		pending := *tr
		r.mu.RUnlock()
		pending.PendingJobName = job.Name
		pending.JobCreateDeadline = deadline
		if err := r.taskRunStore.Save(createCtx, &pending); err != nil {
			return nil, fmt.Errorf("recording job create attempt: %w", err)
		}
	}

	created, err := r.k8sClient.BatchV1().Jobs(r.namespace).Create(createCtx, job, metav1.CreateOptions{})
	if err == nil || tr == nil || jobCreateRejected(err) {
		return created, err
	}

	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), jobLookupTimeout)
	defer cancel()
	existing, lookupErr := r.taskRunJob(checkCtx, job.Name)
	if lookupErr == nil && existing != nil {
		return existing, nil
	}

	r.mu.Lock()
	tr.PendingJobName = job.Name
	tr.JobCreateDeadline = deadline
	r.mu.Unlock()
	r.recoverClaims.Store(true)
	if lookupErr != nil {
		return nil, fmt.Errorf("checking job %q after create error: %w", job.Name, lookupErr)
	}
	return nil, fmt.Errorf("job %q create unconfirmed: %w", job.Name, err)
}

func jobCreateRejected(err error) bool {
	return apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) || apierrors.IsForbidden(err) ||
		apierrors.IsUnauthorized(err) || apierrors.IsNotFound(err) || apierrors.IsMethodNotSupported(err)
}

func (r *Reconciler) lookupPendingJob(ctx context.Context, tr *taskrun.TaskRun, name string) (*batchv1.Job, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, jobLookupTimeout)
	defer cancel()
	job, err := r.taskRunJob(ctx, name)
	waiting := job == nil && err == nil && time.Since(tr.JobCreateDeadline) < jobCreateSettleWindow
	return job, waiting, err
}

func (r *Reconciler) markRelaunchRunning(tr *taskrun.TaskRun, jobName string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := tr.Transition(taskrun.StateRunning); err != nil {
		return err
	}
	tr.JobName = jobName
	tr.ClearPendingJob()
	if tr.ApprovalGateType == "continuation" {
		tr.ApprovalGateType = ""
	}
	clearPreviousAttemptResult(tr)
	return nil
}

func (r *Reconciler) recordLaunchRepository(ctx context.Context, tr *taskrun.TaskRun, repoURL string) error {
	if err := validateRepositoryURLForStorage(repoURL); err != nil {
		if tr.Engine == command.Name {
			err = fmt.Errorf("%w: %w", command.ErrNoRepositorySecret, err)
		}
		r.failUnstartedRun(ctx, tr, err.Error())
		return err
	}
	tr.RepoURL = repoURL
	return nil
}

func (r *Reconciler) failRepositorySecretLaunch(ctx context.Context, tr *taskrun.TaskRun, cause error) bool {
	if !errors.Is(cause, command.ErrNoRepositorySecret) {
		return false
	}
	r.failUnstartedRun(ctx, tr, cause.Error())
	return true
}

func (r *Reconciler) failUnstartedRun(ctx context.Context, tr *taskrun.TaskRun, reason string) {
	r.mu.Lock()
	// A run awaiting its first Job can already be tracked for approval.
	replacingActiveJob := tr.State == taskrun.StateRetrying && r.taskRuns[tr.IdempotencyKey] == tr
	if err := tr.Transition(taskrun.StateFailed); err != nil {
		r.mu.Unlock()
		r.logger.ErrorContext(ctx, "failed to record launch refusal",
			"task_run_id", tr.ID, "error", err)
		return
	}
	tr.RetryCount = tr.MaxRetries
	tr.FailureReason = reason
	tr.DeadlineExceeded = false
	r.mu.Unlock()

	var err error
	if replacingActiveJob {
		err = r.finishFailedJobRun(ctx, tr, reason)
	} else {
		err = r.finishFailedRun(ctx, tr, reason)
	}
	if err != nil {
		r.logger.ErrorContext(ctx, "failed to handle launch refusal",
			"task_run_id", tr.ID, "error", err)
	}
}
