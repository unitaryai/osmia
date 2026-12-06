package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/watchdog"
)

type terminalSaveFailure struct {
	*taskrun.MemoryStore
	fail bool
	id   string
}

func (s *terminalSaveFailure) Save(ctx context.Context, tr *taskrun.TaskRun) error {
	if s.fail && tr.IsTerminal() {
		s.fail = false
		s.id = tr.ID
		return errors.New("store unavailable")
	}
	return s.MemoryStore.Save(ctx, tr)
}

func TestPollRetriesUnsavedTerminalClaim(t *testing.T) {
	for _, tt := range []struct {
		name         string
		buildFailure bool
		recover      bool
	}{
		{name: "completion"},
		{name: "claim release", buildFailure: true},
		{name: "completion during recovery", recover: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			story := keyedStory("1", "shared", time.Now())
			waiting := keyedStory("2", "shared", time.Now())
			cfg := testConfig()
			cfg.Engines.Default = "codex"
			cfg.Concurrency.KeyFrom = &config.ConcurrencyKeySource{CustomField: "Use Case"}
			backend := newMockTicketing(nil)
			store := &terminalSaveFailure{MemoryStore: taskrun.NewMemoryStore(), fail: true}
			client := fake.NewSimpleClientset()
			builder := &mockJobBuilder{}
			r := NewReconciler(cfg, testLogger(), WithTicketing(backend), WithTaskRunStore(store),
				WithEngine(&mockEngine{name: "codex"}), WithK8sClient(client),
				WithNamespace("test-ns"), WithJobBuilder(builder))

			if tt.buildFailure {
				builder.buildErr = errors.New("build failed")
				require.Error(t, r.ProcessTicket(ctx, story))
				builder.buildErr = nil
			} else {
				require.NoError(t, r.ProcessTicket(ctx, story))
				tr, ok := r.GetTaskRun("1-1")
				require.True(t, ok)
				jobs := client.BatchV1().Jobs("test-ns")
				job, err := jobs.Get(ctx, tr.JobName, metav1.GetOptions{})
				require.NoError(t, err)
				job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: "True"}}
				_, err = jobs.UpdateStatus(ctx, job, metav1.UpdateOptions{})
				require.NoError(t, err)
				require.NoError(t, r.reconcileOnce(ctx))
			}
			require.NotEmpty(t, store.id)
			run, err := store.Get(ctx, store.id)
			require.NoError(t, err)
			require.False(t, run.IsTerminal())

			backend.tickets = append(backend.tickets, waiting)
			require.True(t, r.tick(ctx, !tt.recover))
			run, err = store.Get(ctx, store.id)
			require.NoError(t, err)
			assert.True(t, run.IsTerminal())
			assert.Contains(t, backend.markedProgress, waiting.ID)
		})
	}
}

func TestWatchdogWaitsForForegroundDeletionBeforeRetry(t *testing.T) {
	ctx := t.Context()
	story := keyedStory("1", "shared", time.Now())
	client := fake.NewSimpleClientset()
	var requested string
	client.PrependReactor("delete", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		deletion := action.(k8stesting.DeleteAction)
		requested = deletion.GetName()
		require.NotNil(t, deletion.GetDeleteOptions().PropagationPolicy)
		assert.Equal(t, metav1.DeletePropagationForeground, *deletion.GetDeleteOptions().PropagationPolicy)
		return true, nil, nil // Pods still exist, so Kubernetes retains the Job.
	})
	cfg := testConfig()
	cfg.Engines.Default = "codex"
	wdCfg := watchdog.DefaultConfig()
	wdCfg.Rules.MaxCostPerJob = 1
	wdCfg.MinConsecutiveTicks = 1
	r := NewReconciler(cfg, testLogger(), WithTicketing(newMockTicketing(nil)),
		WithEngine(&mockEngine{name: "codex"}), WithK8sClient(client),
		WithNamespace("test-ns"), WithJobBuilder(&mockJobBuilder{}),
		WithWatchdog(watchdog.New(wdCfg, testLogger())))

	require.NoError(t, r.ProcessTicket(ctx, story))
	tr, ok := r.GetTaskRun("1-1")
	require.True(t, ok)
	original := tr.JobName
	tr.CostUSD = 2
	tr.CreatedAt = time.Now().Add(-time.Hour)
	r.runWatchdogChecks(ctx)
	require.NoError(t, r.reconcileOnce(ctx))
	jobs := client.BatchV1().Jobs("test-ns")
	list, err := jobs.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, original, requested)
	require.Len(t, list.Items, 1)
	assert.Equal(t, original, tr.JobName)
	assert.Zero(t, tr.RetryCount)

	require.NoError(t, client.Tracker().Delete(batchv1.SchemeGroupVersion.WithResource("jobs"), "test-ns", original))
	require.NoError(t, r.reconcileOnce(ctx))
	assert.Equal(t, 1, tr.RetryCount)
	assert.NotEqual(t, original, tr.JobName)
}
