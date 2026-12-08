package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/unitaryai/osmia/internal/agentstream"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
)

const (
	shadowPodTerminationWait    = time.Minute
	shadowPodTerminationFailure = "shadow result missing: pod did not finish terminating"
	shadowLogReadTimeout        = 10 * time.Second
	shadowLogRetryWindow        = time.Minute
)

var errShadowPodTerminating = errors.New("owned shadow job pod is still terminating")

func (r *Reconciler) completeShadowAttempt(ctx context.Context, tr *taskrun.TaskRun, job *batchv1.Job, condition batchv1.JobCondition) {
	result, failure, err := r.readShadowResult(ctx, tr.CurrentEngine, job, condition)
	if err != nil {
		r.logger.WarnContext(ctx, "could not read shadow result; will retry",
			"task_run_id", tr.ID, "error", err)
		return
	}
	if failure != "" {
		if condition.Type == batchv1.JobFailed {
			failure = jobFailureReason(condition, failure)
		}
		r.handleJobFailed(ctx, tr, failure)
		return
	}
	r.mu.Lock()
	tr.Result = result
	tr.CostUSD = result.CostEstimateUSD
	r.mu.Unlock()
	if condition.Type == batchv1.JobFailed {
		r.handleJobFailed(ctx, tr, jobFailureReason(condition, ""))
		return
	}
	r.handleJobComplete(ctx, tr)
}

func jobFailureReason(condition batchv1.JobCondition, fallback string) string {
	if condition.Message != "" {
		return condition.Message
	}
	if condition.Reason != "" {
		return condition.Reason
	}
	return fallback
}

func (r *Reconciler) readShadowResult(ctx context.Context, engineName string, job *batchv1.Job, condition batchv1.JobCondition) (*engine.TaskResult, string, error) {
	pods := r.k8sClient.CoreV1().Pods(r.namespace)
	list, err := pods.List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set{batchv1.JobNameLabel: job.Name}.String(),
	})
	if err != nil {
		if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
			return nil, "shadow result unavailable: access to job pods was denied", nil
		}
		return nil, "", fmt.Errorf("listing shadow job pods: %w", err)
	}
	podName, terminated, terminating := shadowResultPod(list.Items, job, condition.Type)
	if terminating {
		if time.Since(condition.LastTransitionTime.Time) < shadowPodTerminationWait {
			return nil, "", errShadowPodTerminating
		}
		return nil, shadowPodTerminationFailure, nil
	}
	if terminated == nil {
		return nil, "shadow result missing: no owned pod matches the job outcome", nil
	}
	var cost *agentstream.CostEvent
	if engineName == "claude-code" {
		logCtx, cancel := context.WithTimeout(ctx, shadowLogReadTimeout)
		defer cancel()
		stream, err := pods.GetLogs(podName, &corev1.PodLogOptions{Container: "agent"}).Stream(logCtx)
		if err == nil {
			var result *engine.TaskResult
			result, cost, err = readClaudeShadowResult(logCtx, r.logger, stream)
			if err == nil && result != nil {
				applyShadowTelemetry(result, cost)
				return result, "", nil
			}
		}
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsForbidden(err) && !apierrors.IsUnauthorized(err) {
			if ctx.Err() != nil || time.Since(condition.LastTransitionTime.Time) < shadowLogRetryWindow {
				return nil, "", fmt.Errorf("reading Claude shadow pod logs: %w", err)
			}
			r.logger.WarnContext(ctx, "shadow log collection deadline elapsed; using pod termination message", "job", job.Name, "error", err)
		}
	}
	if strings.TrimSpace(terminated.Message) == "" {
		return nil, "shadow result missing from agent output", nil
	}
	result := parseShadowPayload([]byte(terminated.Message))
	if result == nil {
		return nil, "shadow result malformed: expected success and summary", nil
	}
	applyShadowTelemetry(result, cost)
	return result, "", nil
}

func shadowResultPod(pods []corev1.Pod, job *batchv1.Job, condition batchv1.JobConditionType) (string, *corev1.ContainerStateTerminated, bool) {
	phase := corev1.PodFailed
	if condition == batchv1.JobComplete {
		phase = corev1.PodSucceeded
	}
	var selected *corev1.ContainerStateTerminated
	var selectedName string
	terminating := false
	for _, pod := range pods {
		owner := metav1.GetControllerOfNoCopy(&pod)
		if job.UID == "" || owner == nil || owner.Kind != "Job" || owner.UID != job.UID {
			continue
		}
		if pod.Status.Phase != phase {
			if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
				terminating = true
			}
			continue
		}
		for _, container := range pod.Status.ContainerStatuses {
			if container.Name != "agent" {
				continue
			}
			terminated := container.State.Terminated
			if terminated == nil {
				terminating = terminating || pod.DeletionTimestamp != nil
				continue
			}
			if selected == nil || terminated.FinishedAt.After(selected.FinishedAt.Time) ||
				(terminated.FinishedAt.Equal(&selected.FinishedAt) && pod.Name < selectedName) {
				selected, selectedName = terminated, pod.Name
			}
		}
	}
	return selectedName, selected, terminating
}

func readClaudeShadowResult(ctx context.Context, logger *slog.Logger, logs io.ReadCloser) (*engine.TaskResult, *agentstream.CostEvent, error) {
	var result *engine.TaskResult
	var cost *agentstream.CostEvent
	err := agentstream.NewReader(logger).VisitStream(ctx, logs, func(event *agentstream.StreamEvent) error {
		switch parsed := event.Parsed.(type) {
		case *agentstream.CostEvent:
			cost = parsed
		case *agentstream.ResultEvent:
			if parsed.TotalCostUSD != nil || parsed.Usage != nil {
				total := agentstream.CostEvent{}
				if cost != nil {
					total = *cost
				}
				if parsed.Usage != nil {
					total.InputTokens = parsed.Usage.InputTokens
					total.OutputTokens = parsed.Usage.OutputTokens
				}
				if parsed.TotalCostUSD != nil {
					total.CostUSD = *parsed.TotalCostUSD
				}
				cost = &total
			}
			if valid := parseShadowPayload(parsed.RawStructured); valid != nil {
				valid.RawStructured, valid.RawResult = valid.RawResult, nil
				result = valid
			}
		}
		return nil
	})
	return result, cost, err
}

func applyShadowTelemetry(result *engine.TaskResult, cost *agentstream.CostEvent) {
	if cost != nil {
		result.CostEstimateUSD = cost.CostUSD
		result.TokenUsage = &engine.TokenUsage{InputTokens: cost.InputTokens, OutputTokens: cost.OutputTokens}
	}
}

func parseShadowPayload(raw []byte) *engine.TaskResult {
	raw = bytes.TrimSpace(raw)
	var payload struct {
		engine.TaskResult
		Success *bool   `json:"success"`
		Summary *string `json:"summary"`
	}
	if json.Unmarshal(raw, &payload) != nil || payload.Success == nil || payload.Summary == nil || strings.TrimSpace(*payload.Summary) == "" {
		return nil
	}
	result := payload.TaskResult
	result.Success, result.Summary = *payload.Success, *payload.Summary
	// Engine output may contain arbitrary extra fields, including fields
	// whose names match the controller's result envelopes.
	result.RawStructured, result.RawResult = nil, json.RawMessage(bytes.Clone(raw))
	return &result
}
