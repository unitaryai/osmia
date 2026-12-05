package controller

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/plugin/review"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

func TestShadowTicketOutcome(t *testing.T) {
	for _, tt := range []struct {
		name      string
		success   bool
		condition batchv1.JobConditionType
		state     taskrun.State
	}{
		{"success without a branch or merge request", true, batchv1.JobComplete, taskrun.StateSucceeded},
		{"agent reports failure", false, batchv1.JobComplete, taskrun.StateFailed},
		{"failed job with a result", false, batchv1.JobFailed, taskrun.StateFailed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			ticket := ticketing.Ticket{ID: "T-1", Title: "Review logging", RepoURL: "https://github.com/org/repo"}
			backend := newMockTicketing([]ticketing.Ticket{ticket})
			store := openShadowTestStore(t, filepath.Join(t.TempDir(), "taskruns.db"))
			defer func() { require.NoError(t, store.Close()) }()
			k8s := fake.NewSimpleClientset()
			notifier := &shadowTestNotifier{}
			reviewer := &shadowTestReviewer{}
			r := newShadowTestReconciler(backend, store, k8s, WithNotifier(notifier), WithReviewBackend(reviewer))

			require.NoError(t, r.reconcileOnce(ctx))
			jobs := k8s.BatchV1().Jobs("test-ns")
			created, err := jobs.List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			require.Len(t, created.Items, 1)
			job := &created.Items[0]
			raw := fmt.Sprintf(`{"success":%t,"summary":"checked logging","tests_passed":4,"answer":{"files":2}}`, tt.success)
			_, err = k8s.CoreV1().Pods("test-ns").Create(ctx, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "shadow-pod", Labels: map[string]string{batchv1.JobNameLabel: job.Name}},
				Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
					Name:  "agent",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: raw}},
				}}},
			}, metav1.CreateOptions{})
			require.NoError(t, err)
			job.Status.Conditions = []batchv1.JobCondition{{Type: tt.condition, Status: corev1.ConditionTrue}}
			_, err = jobs.UpdateStatus(ctx, job, metav1.UpdateOptions{})
			require.NoError(t, err)

			require.NoError(t, r.reconcileOnce(ctx))
			require.NoError(t, r.reconcileOnce(ctx))
			runs, err := store.ListByTicketID(ctx, ticket.ID)
			require.NoError(t, err)
			require.Len(t, runs, 1)
			run := runs[0]
			assert.True(t, run.Shadow)
			assert.Equal(t, tt.state, run.State)
			require.NotNil(t, run.Result)
			assert.Equal(t, tt.success, run.Result.Success)
			assert.Equal(t, "checked logging", run.Result.Summary)
			assert.JSONEq(t, raw, string(run.Result.RawResult))
			assert.Empty(t, run.Result.BranchName)
			assert.Empty(t, run.Result.MergeRequestURL)
			assert.Zero(t, reviewer.calls)
			assert.Empty(t, backend.markedProgress)
			assert.Empty(t, backend.markedComplete)
			assert.Empty(t, backend.markedFailed)
			assert.Empty(t, backend.comments)
			assert.Equal(t, []string{"[Shadow run] Review logging", "[Shadow run] Review logging"}, notifier.titles)
			created, err = jobs.List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			assert.Len(t, created.Items, 1)
		})
	}
}

func TestShadowTicketDeduplicatesAfterRestart(t *testing.T) {
	ctx := t.Context()
	ticket := ticketing.Ticket{ID: "T-1", Title: "Review logging", RepoURL: "https://github.com/org/repo"}
	backend := newMockTicketing([]ticketing.Ticket{ticket})
	path := filepath.Join(t.TempDir(), "taskruns.db")
	store := openShadowTestStore(t, path)
	k8s := fake.NewSimpleClientset()
	r := newShadowTestReconciler(backend, store, k8s)

	require.NoError(t, r.reconcileOnce(ctx))
	require.NoError(t, r.reconcileOnce(ctx))
	require.NoError(t, r.ProcessTicket(ctx, ticket))
	require.NoError(t, store.Close())

	// The Job and SQLite file outlive the reconciler and its in-memory maps.
	reopened := openShadowTestStore(t, path)
	defer func() { require.NoError(t, reopened.Close()) }()
	restarted := newShadowTestReconciler(backend, reopened, k8s)
	require.NoError(t, restarted.reconcileOnce(ctx))
	require.NoError(t, restarted.ProcessTicket(ctx, ticket))

	var creates int
	for _, action := range k8s.Actions() {
		if action.Matches("create", "jobs") {
			creates++
		}
	}
	assert.Equal(t, 1, creates)
}

func openShadowTestStore(t *testing.T, path string) *taskrun.SQLiteStore {
	t.Helper()
	store, err := taskrun.NewSQLiteStore(t.Context(), path, testLogger())
	require.NoError(t, err)
	return store
}

func newShadowTestReconciler(backend ticketing.Backend, store *taskrun.SQLiteStore, k8s *fake.Clientset, extra ...ReconcilerOption) *Reconciler {
	cfg := testConfig()
	cfg.Engines.Default = "codex"
	cfg.Shadow = true
	cfg.CodeReview = config.CodeReviewConfig{Enabled: true}
	cfg.GuardRails.ApprovalGates = []string{"pre_start", "pre_merge"}
	opts := []ReconcilerOption{
		WithTicketing(backend), WithTaskRunStore(store), WithK8sClient(k8s),
		WithNamespace("test-ns"), WithEngine(&mockEngine{name: "codex"}), WithJobBuilder(&mockJobBuilder{}),
	}
	return NewReconciler(cfg, testLogger(), append(opts, extra...)...)
}

type shadowTestReviewer struct {
	review.Backend
	calls int
}

func (r *shadowTestReviewer) ReviewDiff(context.Context, string, string) (*review.GateResult, error) {
	r.calls++
	return &review.GateResult{}, nil
}

type shadowTestNotifier struct {
	spyNotifier
	titles []string
}

func (n *shadowTestNotifier) NotifyStart(_ context.Context, ticket ticketing.Ticket) (string, error) {
	n.titles = append(n.titles, ticket.Title)
	return "thread", nil
}

func (n *shadowTestNotifier) NotifyComplete(_ context.Context, ticket ticketing.Ticket, _ engine.TaskResult, _ string) error {
	n.titles = append(n.titles, ticket.Title)
	return nil
}
