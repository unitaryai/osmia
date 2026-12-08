package controller

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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

func TestRejectionDuringApprovedLaunchIsIgnored(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cfg := testConfig()
	cfg.Engines.Default = "codex"
	cfg.GuardRails.ApprovalGates = []string{"pre_start"}
	story := keyedStory("1", "shared", time.Now())
	backend := newMockTicketing(nil)
	client := fake.NewSimpleClientset()
	builder := &heldJobBuilder{entered: make(chan struct{}), proceed: make(chan struct{})}
	r := NewReconciler(cfg, testLogger(), WithTicketing(backend), WithK8sClient(client),
		WithNamespace("test-ns"), WithJobBuilder(builder), WithEngine(&mockEngine{name: "codex"}))

	require.NoError(t, r.ProcessTicket(ctx, story))
	tr, ok := r.GetTaskRun("1-1")
	require.True(t, ok)
	approved := make(chan error, 1)
	go func() { approved <- r.ResolveApproval(ctx, tr.ID, true, "reviewer") }()
	select {
	case <-builder.entered:
	case <-ctx.Done():
		t.Fatal("approval did not reach Job creation")
	}
	rejected := r.ResolveApproval(ctx, tr.ID, false, "other reviewer")
	close(builder.proceed)
	require.NoError(t, <-approved)
	assert.NoError(t, rejected)
	assert.Empty(t, backend.markedFailed)
	assert.Equal(t, taskrun.StateRunning, tr.State)
}

func TestWatchdogFailureSurvivesRestartAfterJobDeletion(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "runs.db")
	store, err := taskrun.NewSQLiteStore(ctx, path, testLogger())
	require.NoError(t, err)
	client := fake.NewSimpleClientset()
	cfg := testConfig()
	cfg.Engines.Default = "codex"
	wdCfg := watchdog.DefaultConfig()
	wdCfg.Rules.MaxCostPerJob = 1
	wdCfg.MinConsecutiveTicks = 1
	backend := newMockTicketing(nil)
	newReconciler := func(store taskrun.TaskRunStore) *Reconciler {
		return NewReconciler(cfg, testLogger(), WithTicketing(backend), WithTaskRunStore(store),
			WithEngine(&mockEngine{name: "codex"}), WithK8sClient(client),
			WithNamespace("test-ns"), WithJobBuilder(&mockJobBuilder{}),
			WithWatchdog(watchdog.New(wdCfg, testLogger())))
	}
	r := newReconciler(store)
	require.NoError(t, r.ProcessTicket(ctx, keyedStory("1", "shared", time.Now())))
	tr, ok := r.GetTaskRun("1-1")
	require.True(t, ok)
	tr.MaxRetries = 0
	tr.CostUSD = 2
	tr.CreatedAt = time.Now().Add(-time.Hour)
	client.PrependReactor("delete", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		saved, err := store.Get(ctx, tr.ID)
		require.NoError(t, err)
		assert.Contains(t, saved.WatchdogTerminationReason, "cost")
		return false, nil, nil
	})
	r.runWatchdogChecks(ctx)
	require.NoError(t, r.reconcileOnce(ctx))
	jobs, err := client.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, jobs.Items)
	require.NoError(t, store.Close())

	store, err = taskrun.NewSQLiteStore(ctx, path, testLogger())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	require.True(t, newReconciler(store).restoreRunningJobs(ctx))
	assert.Equal(t, []string{"1"}, backend.markedFailed)
	if assert.Len(t, backend.failReasons, 1) {
		assert.Contains(t, backend.failReasons[0], "cost")
	}
}

func TestDeletingReplacementKeepsClaim(t *testing.T) {
	ctx := t.Context()
	client := fake.NewSimpleClientset()
	var replacementName string
	client.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		job := action.(k8stesting.CreateAction).GetObject().(*batchv1.Job)
		if !strings.HasSuffix(job.Name, "-r1") {
			return false, nil, nil
		}
		replacementName = job.Name
		now := metav1.Now()
		job.DeletionTimestamp = &now
		job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: "True"}}
		return false, nil, nil
	})
	cfg := testConfig()
	cfg.Engines.Default = "codex"
	cfg.Concurrency.KeyFrom = &config.ConcurrencyKeySource{CustomField: "Use Case"}
	backend := newMockTicketing(nil)
	r := NewReconciler(cfg, testLogger(), WithTicketing(backend), WithK8sClient(client),
		WithNamespace("test-ns"), WithJobBuilder(&mockJobBuilder{}), WithEngine(&mockEngine{name: "codex"}))
	r.jobsRecovered.Store(true)
	story := keyedStory("1", "shared", time.Now())
	waiting := keyedStory("2", "shared", time.Now())
	require.NoError(t, r.ProcessTicket(ctx, story))
	tr, ok := r.GetTaskRun("1-1")
	require.True(t, ok)
	jobs := client.BatchV1().Jobs("test-ns")
	original, err := jobs.Get(ctx, tr.JobName, metav1.GetOptions{})
	require.NoError(t, err)
	original.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: "True"}}
	_, err = jobs.UpdateStatus(ctx, original, metav1.UpdateOptions{})
	require.NoError(t, err)

	require.NoError(t, r.reconcileOnce(ctx))
	require.Equal(t, replacementName, tr.JobName)
	backend.tickets = append(backend.tickets, waiting)
	require.NoError(t, r.reconcileOnce(ctx))
	assert.Equal(t, taskrun.StateRunning, tr.State)
	assert.Equal(t, []string{"1"}, backend.markedProgress)

	require.NoError(t, jobs.Delete(ctx, replacementName, metav1.DeleteOptions{}))
	require.NoError(t, r.reconcileOnce(ctx))
	require.True(t, tr.IsTerminal())
	require.NoError(t, r.reconcileOnce(ctx))
	assert.Equal(t, []string{"1", "2"}, backend.markedProgress)
}

func TestUnconfirmedJobCreateKeepsClaim(t *testing.T) {
	for _, tt := range []struct {
		name        string
		replacement bool
		appears     bool
	}{
		{name: "initial job appears", appears: true},
		{name: "replacement job was stored", replacement: true, appears: true},
		{name: "initial job never appears"},
		{name: "replacement job never appears", replacement: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			client := fake.NewSimpleClientset()
			loseResponse := !tt.replacement
			var late *batchv1.Job
			var loseLookup bool
			client.PrependReactor("get", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if loseLookup && action.(k8stesting.GetAction).GetName() == late.Name {
					loseLookup = false
					return true, nil, apierrors.NewTimeoutError("job lookup unavailable", 0)
				}
				return false, nil, nil
			})
			client.PrependReactor("delete", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if late != nil && action.(k8stesting.DeleteAction).GetName() == late.Name {
					return true, nil, apierrors.NewTimeoutError("job deletion unavailable", 0)
				}
				return false, nil, nil
			})
			client.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if !loseResponse {
					return false, nil, nil
				}
				loseResponse = false
				late = action.(k8stesting.CreateAction).GetObject().(*batchv1.Job)
				if tt.replacement && tt.appears {
					loseLookup = true
					require.NoError(t, client.Tracker().Add(late))
				}
				return true, nil, apierrors.NewTimeoutError("create response lost", 0)
			})
			cfg := testConfig()
			cfg.Engines.Default = "codex"
			cfg.Concurrency.KeyFrom = &config.ConcurrencyKeySource{CustomField: "Use Case"}
			path := filepath.Join(t.TempDir(), "runs.db")
			store, err := taskrun.NewSQLiteStore(ctx, path, testLogger())
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, store.Close()) })
			backend := newMockTicketing(nil)
			newReconciler := func() *Reconciler {
				return NewReconciler(cfg, testLogger(), WithTicketing(backend), WithK8sClient(client),
					WithNamespace("test-ns"), WithTaskRunStore(store), WithJobBuilder(&mockJobBuilder{}),
					WithEngine(&mockEngine{name: "codex"}), WithSecretsResolver(testResolver(t)))
			}
			r := newReconciler()
			story := keyedStory("1", "shared", time.Now())
			withSecret := !tt.replacement && tt.appears
			if withSecret {
				story.Description = "<!-- osmia:secrets\n- ref: vault://secret/data/db#url\n  env: DATABASE_URL\n-->"
			}
			waiting := keyedStory("2", "shared", time.Now())
			jobs := client.BatchV1().Jobs("test-ns")
			err = r.ProcessTicket(ctx, story)
			if tt.replacement {
				require.NoError(t, err)
				tr, ok := r.GetTaskRun("1-1")
				require.True(t, ok)
				original, err := jobs.Get(ctx, tr.JobName, metav1.GetOptions{})
				require.NoError(t, err)
				original.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: "True"}}
				_, err = jobs.UpdateStatus(ctx, original, metav1.UpdateOptions{})
				require.NoError(t, err)
				loseResponse = true
				require.NoError(t, r.reconcileOnce(ctx))
			} else {
				require.Error(t, err)
			}

			require.NotNil(t, late)
			require.NoError(t, r.ProcessTicket(ctx, waiting))
			assert.NotContains(t, backend.markedProgress, waiting.ID, "an unconfirmed create cannot free the claim")
			require.NoError(t, store.Close())
			store, err = taskrun.NewSQLiteStore(ctx, path, testLogger())
			require.NoError(t, err)
			runs, err := store.ListByTicketID(ctx, story.ID)
			require.NoError(t, err)
			require.Len(t, runs, 1)
			missing := runs[0]
			require.False(t, missing.IsTerminal())
			assert.Equal(t, late.Name, missing.PendingJobName)
			require.False(t, missing.JobCreateDeadline.IsZero())

			r = newReconciler()
			require.True(t, r.restoreRunningJobs(ctx))
			require.NoError(t, r.ProcessTicket(ctx, waiting))
			assert.NotContains(t, backend.markedProgress, waiting.ID, "a restart cannot free the unconfirmed claim")

			if tt.appears {
				if !tt.replacement {
					require.NoError(t, client.Tracker().Add(late))
				}
				require.True(t, r.tick(ctx, true))
				tr, ok := r.GetTaskRun("1-1")
				require.True(t, ok)
				assert.Equal(t, late.Name, tr.JobName)
				assert.Equal(t, taskrun.StateRunning, tr.State)
				require.True(t, r.tick(ctx, true))
				assert.Equal(t, []string{story.ID}, backend.markedProgress)
				if withSecret {
					secret, err := client.CoreV1().Secrets("test-ns").Get(ctx, taskSecretName(tr.ID), metav1.GetOptions{})
					require.NoError(t, err)
					require.Len(t, secret.OwnerReferences, 1)
					assert.Equal(t, late.Name, secret.OwnerReferences[0].Name)
				}
				return
			}

			missing.JobCreateDeadline = time.Now().Add(-100 * time.Second)
			require.NoError(t, store.Save(ctx, missing))
			require.True(t, r.tick(ctx, true))
			require.NoError(t, r.ProcessTicket(ctx, waiting))
			assert.NotContains(t, backend.markedProgress, waiting.ID, "the settle window is still open")

			missing.JobCreateDeadline = time.Now().Add(-2 * time.Minute)
			require.NoError(t, store.Save(ctx, missing))
			require.True(t, r.tick(ctx, true))
			require.NoError(t, r.ProcessTicket(ctx, waiting))
			assert.Contains(t, backend.markedProgress, waiting.ID)
		})
	}
}
