package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	"github.com/unitaryai/osmia/internal/agentstream"
	"github.com/unitaryai/osmia/internal/agentstream/adapters"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
)

const (
	finalResultAttempts = 3
	finalResultTimeout  = 2 * time.Second
	finalResultBackoff  = 100 * time.Millisecond
)

var errCommandPodUnknown = errors.New("command outcome unknown: no unique terminal pod")

type commandStreamResult struct {
	podUID types.UID
	result *engine.TaskResult
}

type commandOutcome struct {
	result       *engine.TaskResult
	neverStarted bool
	startedAt    *time.Time
	finishedAt   *time.Time
	podUID       string
}

// completeCommandAttempt runs with the observed Job attempt claimed.
func (r *Reconciler) completeCommandAttempt(ctx context.Context, tr *taskrun.TaskRun, job *batchv1.Job, condition batchv1.JobCondition, format *adapters.Format) {
	outcome, err := r.collectFinalResult(ctx, tr, job, condition.Type, format)
	jobFailureReason := condition.Message
	if jobFailureReason == "" {
		jobFailureReason = condition.Reason
	}
	r.mu.Lock()
	tr.Result = outcome.result
	tr.AttemptStartedAt = outcome.startedAt
	tr.AttemptFinishedAt = outcome.finishedAt
	tr.AttemptPodUID = outcome.podUID
	r.mu.Unlock()
	if err != nil {
		r.cancelStreamReader(tr.ID)
		reason := "could not read completed command pod logs"
		if errors.Is(err, errCommandPodUnknown) {
			reason = errCommandPodUnknown.Error()
		}
		r.logger.WarnContext(ctx, reason, "task_run_id", tr.ID, "error", err)
		if condition.Type == batchv1.JobFailed && jobFailureReason != "" {
			reason = jobFailureReason
		}
		r.failJob(ctx, tr, reason, false)
		return
	}
	if outcome.neverStarted {
		r.handleJobFailed(ctx, tr, jobFailureReason)
		return
	}
	if outcome.result == nil {
		r.failJob(ctx, tr, "command did not emit a valid final result", false)
		return
	}
	if !outcome.result.Success {
		r.handleJobFailed(ctx, tr, reportedFailureReason(outcome.result))
		return
	}
	if condition.Type == batchv1.JobFailed {
		r.failJob(ctx, tr, jobFailureReason, false)
		return
	}
	r.handleJobComplete(ctx, tr)
}

func (r *Reconciler) collectFinalResult(ctx context.Context, tr *taskrun.TaskRun, job *batchv1.Job, condition batchv1.JobConditionType, format *adapters.Format) (commandOutcome, error) {
	reader := format.NewReader(r.logger.With("task_run_id", tr.ID))
	var err error
	for attempt := range finalResultAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return commandOutcome{}, ctx.Err()
			case <-time.After(finalResultBackoff):
			}
		}
		var outcome commandOutcome
		outcome, err = r.readCompletedResult(ctx, tr, job, condition, reader)
		if err == nil {
			return outcome, nil
		}
	}
	return commandOutcome{}, err
}

func (r *Reconciler) readCompletedResult(ctx context.Context, tr *taskrun.TaskRun, job *batchv1.Job, condition batchv1.JobConditionType, reader *agentstream.Reader) (commandOutcome, error) {
	ctx, cancel := context.WithTimeout(ctx, finalResultTimeout)
	defer cancel()
	pod, err := r.completedCommandPod(ctx, job, condition)
	if err != nil {
		return commandOutcome{}, err
	}
	if pod == nil {
		r.cancelStreamReader(tr.ID)
		r.mu.RLock()
		observedStart := r.podNames[tr.ID] != "" || r.commandResults[tr.ID].result != nil
		r.mu.RUnlock()
		if observedStart {
			return commandOutcome{}, fmt.Errorf("%w: the log reader previously found a started container", errCommandPodUnknown)
		}
		return commandOutcome{neverStarted: true}, nil
	}

	r.drainStreamReader(ctx, tr.ID)
	r.mu.RLock()
	cached := r.commandResults[tr.ID]
	r.mu.RUnlock()
	outcome := commandOutcome{podUID: string(pod.UID)}
	if terminated := terminatedCommandContainer(pod); terminated != nil {
		if !terminated.StartedAt.IsZero() {
			outcome.startedAt = &terminated.StartedAt.Time
		}
		if !terminated.FinishedAt.IsZero() {
			outcome.finishedAt = &terminated.FinishedAt.Time
		}
	}
	if cached.podUID == pod.UID && cached.result != nil {
		outcome.result = cached.result
		return outcome, nil
	}
	event, err := reader.ReadCompletedResult(ctx, r.k8sClient, r.namespace, pod.Name, "agent")
	if err != nil || event == nil {
		return commandOutcome{}, err
	}
	outcome.result = taskResultFromEvent(event, agentstream.CostEvent{})
	return outcome, nil
}

func terminatedCommandContainer(pod *corev1.Pod) *corev1.ContainerStateTerminated {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == "agent" {
			return status.State.Terminated
		}
	}
	return nil
}

// completedCommandPod returns nil only when the failed Job did not start the
// command. Missing or conflicting evidence is an unknown outcome.
func (r *Reconciler) completedCommandPod(ctx context.Context, job *batchv1.Job, condition batchv1.JobConditionType) (*corev1.Pod, error) {
	if job.UID == "" {
		return nil, fmt.Errorf("%w: job %s has no uid", errCommandPodUnknown, job.Name)
	}
	selector := labels.Set{batchv1.ControllerUidLabel: string(job.UID)}.String()
	pods, err := r.k8sClient.CoreV1().Pods(r.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, err
	}

	phase := corev1.PodSucceeded
	if condition == batchv1.JobFailed {
		phase = corev1.PodFailed
	}
	var terminal *corev1.Pod
	var startedPods, knownFailed, knownSucceeded int32
	for i := range pods.Items {
		pod := &pods.Items[i]
		owner := metav1.GetControllerOfNoCopy(pod)
		if owner == nil || owner.Kind != "Job" || owner.UID != job.UID {
			continue
		}
		if pod.Status.Phase == corev1.PodFailed {
			knownFailed++
		}
		if pod.Status.Phase == corev1.PodSucceeded {
			knownSucceeded++
		}
		started, terminated := commandContainerStatus(pod)
		if started {
			startedPods++
		}
		if pod.Status.Phase != phase || !terminated {
			continue
		}
		if terminal != nil || pod.UID == "" {
			return nil, fmt.Errorf("%w for job %s", errCommandPodUnknown, job.Name)
		}
		terminal = pod
	}
	if terminal != nil {
		if (condition == batchv1.JobFailed && (startedPods > 1 || job.Status.Failed > knownFailed || job.Status.Succeeded != 0)) ||
			(condition == batchv1.JobComplete && (knownSucceeded > 1 || job.Status.Succeeded > knownSucceeded)) {
			return nil, fmt.Errorf("%w for job %s", errCommandPodUnknown, job.Name)
		}
		return terminal, nil
	}
	uncounted := job.Status.UncountedTerminatedPods
	allCounted := uncounted == nil || (len(uncounted.Succeeded) == 0 && len(uncounted.Failed) == 0)
	if condition == batchv1.JobFailed && startedPods == 0 && job.Status.Failed <= knownFailed &&
		job.Status.Active == 0 && job.Status.Succeeded == 0 && allCounted {
		return nil, nil
	}
	return nil, fmt.Errorf("%w for job %s", errCommandPodUnknown, job.Name)
}

// commandContainerStatus reports whether the tool may have started and
// whether this pod has a single terminated invocation to read.
func commandContainerStatus(pod *corev1.Pod) (started, terminated bool) {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name != "agent" {
			continue
		}
		if status.RestartCount > 0 || status.LastTerminationState.Terminated != nil {
			return true, false
		}
		if state := status.State.Terminated; state != nil {
			// Kubelet can synthesise this status when container history is unavailable.
			if state.Reason == "ContainerStatusUnknown" {
				return true, false
			}
			if state.StartedAt.IsZero() && (state.Reason == "StartError" || state.Reason == "ContainerCannotRun") {
				return false, false
			}
			return true, true
		}
		return status.State.Waiting == nil || status.State.Waiting.Reason == "CrashLoopBackOff" ||
			status.ContainerID != "" || status.Ready || (status.Started != nil && *status.Started), false
	}
	return pod.Status.Phase == corev1.PodRunning || pod.Status.Phase == corev1.PodSucceeded || pod.Status.StartTime != nil, false
}

func taskResultFromEvent(result *agentstream.ResultEvent, cost agentstream.CostEvent) *engine.TaskResult {
	return &engine.TaskResult{
		Success:         result.Success,
		Summary:         result.Summary,
		MergeRequestURL: result.MergeRequestURL,
		BranchName:      result.BranchName,
		RawStructured:   result.RawStructured,
		CostEstimateUSD: cost.CostUSD,
		TokenUsage: &engine.TokenUsage{
			InputTokens:  cost.InputTokens,
			OutputTokens: cost.OutputTokens,
		},
	}
}
