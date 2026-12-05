package controller

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
)

func (r *Reconciler) checkShadowJobStatus(ctx context.Context, tr *taskrun.TaskRun, job *batchv1.Job) {
	for _, condition := range job.Status.Conditions {
		if condition.Status != corev1.ConditionTrue || (condition.Type != batchv1.JobComplete && condition.Type != batchv1.JobFailed) {
			continue
		}
		result, failure, err := r.readShadowResult(ctx, tr.CurrentEngine, job, condition.Type)
		if err != nil {
			r.logger.WarnContext(ctx, "could not read shadow result; will retry",
				"task_run_id", tr.ID, "error", err)
			return
		}
		if failure != "" {
			r.handleJobFailed(ctx, tr, failure)
			return
		}
		r.mu.Lock()
		tr.Result = result
		r.mu.Unlock()
		if condition.Type == batchv1.JobFailed {
			r.handleJobFailed(ctx, tr, condition.Message)
		} else {
			r.handleJobComplete(ctx, tr)
		}
		return
	}
}

// readShadowResult distinguishes missing or invalid payloads from retryable API reads.
func (r *Reconciler) readShadowResult(ctx context.Context, engineName string, job *batchv1.Job, condition batchv1.JobConditionType) (*engine.TaskResult, string, error) {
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
	podName, terminated := shadowResultPod(list.Items, job, condition)
	if terminated == nil {
		return nil, "shadow result missing: no owned pod matches the job outcome", nil
	}
	if engineName == "claude-code" {
		stream, err := pods.GetLogs(podName, &corev1.PodLogOptions{Container: "agent"}).Stream(ctx)
		if err == nil {
			defer func() { _ = stream.Close() }()
			result, err := readClaudeShadowResult(stream)
			if err != nil {
				return nil, "", err
			}
			if result != nil {
				return result, "", nil
			}
		} else if !apierrors.IsNotFound(err) && !apierrors.IsForbidden(err) && !apierrors.IsUnauthorized(err) {
			return nil, "", fmt.Errorf("reading Claude shadow pod logs: %w", err)
		}
	}
	if strings.TrimSpace(terminated.Message) == "" {
		return nil, "shadow result missing from agent output", nil
	}
	result := parseShadowPayload([]byte(terminated.Message))
	if result == nil {
		return nil, "shadow result malformed: expected success and summary", nil
	}
	return result, "", nil
}

func shadowResultPod(pods []corev1.Pod, job *batchv1.Job, condition batchv1.JobConditionType) (string, *corev1.ContainerStateTerminated) {
	phase := corev1.PodFailed
	if condition == batchv1.JobComplete {
		phase = corev1.PodSucceeded
	}
	var selected *corev1.ContainerStateTerminated
	var selectedName string
	for _, pod := range pods {
		owner := metav1.GetControllerOfNoCopy(&pod)
		if job.UID == "" || owner == nil || owner.Kind != "Job" || owner.UID != job.UID || pod.Status.Phase != phase {
			continue
		}
		for _, container := range pod.Status.ContainerStatuses {
			terminated := container.State.Terminated
			if container.Name != "agent" || terminated == nil {
				continue
			}
			if selected == nil || terminated.FinishedAt.After(selected.FinishedAt.Time) ||
				(terminated.FinishedAt.Equal(&selected.FinishedAt) && pod.Name < selectedName) {
				selected, selectedName = terminated, pod.Name
			}
		}
	}
	return selectedName, selected
}

func readClaudeShadowResult(logs io.Reader) (*engine.TaskResult, error) {
	var result *engine.TaskResult
	scanner := bufio.NewScanner(logs)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		var envelope struct {
			Type       string          `json:"type"`
			Structured json.RawMessage `json:"structured_output"`
		}
		if json.Unmarshal(scanner.Bytes(), &envelope) != nil || envelope.Type != "result" {
			continue
		}
		if parsed := parseShadowPayload(envelope.Structured); parsed != nil {
			parsed.RawStructured, parsed.RawResult = parsed.RawResult, nil
			result = parsed
		}
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, nil
		}
		return nil, fmt.Errorf("scanning Claude shadow pod logs: %w", err)
	}
	return result, nil
}

func parseShadowPayload(raw []byte) *engine.TaskResult {
	raw = bytes.TrimSpace(raw)
	var required struct {
		Success *bool   `json:"success"`
		Summary *string `json:"summary"`
	}
	if json.Unmarshal(raw, &required) != nil || required.Success == nil || required.Summary == nil || strings.TrimSpace(*required.Summary) == "" {
		return nil
	}
	var result engine.TaskResult
	if json.Unmarshal(raw, &result) != nil {
		return nil
	}
	// Engine output may contain arbitrary extra fields, including fields
	// whose names match the controller's result envelopes.
	result.RawStructured, result.RawResult = nil, json.RawMessage(bytes.Clone(raw))
	return &result
}
