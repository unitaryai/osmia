package controller

import (
	"context"
	"time"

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

// collectFinalResult recovers the outcome of the same Job when following its
// logs failed or never started. A readable log without a result is definitive.
func (r *Reconciler) collectFinalResult(ctx context.Context, tr *taskrun.TaskRun, format *adapters.Format) error {
	r.drainStreamReader(ctx, tr.ID)
	r.mu.RLock()
	result, jobName := tr.Result, tr.JobName
	r.mu.RUnlock()
	if result != nil {
		return nil
	}

	reader := format.NewReader(r.logger.With("task_run_id", tr.ID))
	var err error
	for attempt := range finalResultAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(finalResultBackoff):
			}
		}
		var event *agentstream.ResultEvent
		event, err = r.readCompletedResult(ctx, jobName, reader)
		if err != nil {
			continue
		}
		if event != nil {
			r.mu.Lock()
			tr.Result = taskResultFromEvent(event, agentstream.CostEvent{CostUSD: tr.CostUSD})
			r.mu.Unlock()
		}
		return nil
	}
	return err
}

func (r *Reconciler) readCompletedResult(ctx context.Context, jobName string, reader *agentstream.Reader) (*agentstream.ResultEvent, error) {
	ctx, cancel := context.WithTimeout(ctx, finalResultTimeout)
	defer cancel()
	podName, err := r.resolvePodName(ctx, jobName)
	if err != nil {
		return nil, err
	}
	return reader.ReadCompletedResult(ctx, r.k8sClient, r.namespace, podName, "agent")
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
