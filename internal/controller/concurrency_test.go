package controller

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/plugin/scm"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

func keyedStory(id, key string, ready time.Time) ticketing.Ticket {
	return ticketing.Ticket{
		ID: id, RepoURL: "https://github.com/org/repo", ReadyAt: ready,
		CustomFields: map[string]string{"Use Case": key},
	}
}

func TestPollStoryConcurrency(t *testing.T) {
	now := time.Now()
	for _, tt := range []struct {
		name      string
		secondKey string
		limit     int
		want      []string
		wait      bool
	}{
		{name: "same key", secondKey: "one", limit: 5, want: []string{"1"}, wait: true},
		{name: "different keys", secondKey: "two", limit: 5, want: []string{"1", "2"}},
		{name: "missing key", limit: 5, want: []string{"1"}},
		{name: "global limit", secondKey: "two", limit: 1, want: []string{"1"}, wait: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			first := keyedStory("1", "one", now)
			second := keyedStory("2", tt.secondKey, now.Add(time.Minute))
			tb := newMockTicketing([]ticketing.Ticket{second, first})
			cfg := testConfig()
			cfg.Engines.Default = "codex"
			cfg.GuardRails.MaxConcurrentJobs = tt.limit
			cfg.Concurrency.KeyFrom = &config.ConcurrencyKeySource{CustomField: "Use Case"}
			k8s := fake.NewSimpleClientset()
			store, err := taskrun.NewSQLiteStore(t.Context(), ":memory:", testLogger())
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, store.Close()) })
			r := NewReconciler(cfg, testLogger(), WithTicketing(tb), WithK8sClient(k8s),
				WithNamespace("test-ns"), WithJobBuilder(&mockJobBuilder{}), WithTaskRunStore(store),
				WithEngine(&mockEngine{name: "codex"}))
			r.jobsRecovered.Store(true)

			require.NoError(t, r.reconcileOnce(t.Context()))
			jobs := k8s.BatchV1().Jobs("test-ns")
			list, err := jobs.List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			require.Equal(t, tt.want, tb.markedProgress)
			require.Len(t, list.Items, len(tt.want))
			if !tt.wait {
				return
			}

			tb.tickets = []ticketing.Ticket{second}
			job := list.Items[0]
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: "True"}}
			_, err = jobs.UpdateStatus(t.Context(), &job, metav1.UpdateOptions{})
			require.NoError(t, err)
			require.NoError(t, r.reconcileOnce(t.Context()))
			require.NoError(t, r.reconcileOnce(t.Context()))
			assert.Equal(t, []string{"1", "2"}, tb.markedProgress)
			list, err = jobs.List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			assert.Len(t, list.Items, 2)
		})
	}
}

type heldJobBuilder struct {
	mockJobBuilder
	calls   atomic.Int32
	entered chan struct{}
	proceed chan struct{}
}

func (b *heldJobBuilder) Build(id, name string, spec *engine.ExecutionSpec) (*batchv1.Job, error) {
	if b.calls.Add(1) == 1 {
		close(b.entered)
		<-b.proceed
	}
	return b.mockJobBuilder.Build(id, name, spec)
}

func TestPollAndWebhookClaimSameStory(t *testing.T) {
	story := keyedStory("1", "one", time.Now())
	tb := newMockTicketing([]ticketing.Ticket{story})
	k8s := fake.NewSimpleClientset()
	builder := &heldJobBuilder{entered: make(chan struct{}), proceed: make(chan struct{})}
	cfg := testConfig()
	cfg.Engines.Default = "codex"
	r := NewReconciler(cfg, testLogger(), WithTicketing(tb), WithK8sClient(k8s),
		WithNamespace("test-ns"), WithJobBuilder(builder), WithEngine(&mockEngine{name: "codex"}))
	r.jobsRecovered.Store(true)

	pollDone := make(chan error, 1)
	go func() { pollDone <- r.reconcileOnce(t.Context()) }()
	<-builder.entered
	webhookErr := r.ProcessTicket(context.Background(), story)
	close(builder.proceed)
	pollErr := <-pollDone

	require.NoError(t, webhookErr)
	require.NoError(t, pollErr)
	jobs, err := k8s.BatchV1().Jobs("test-ns").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Len(t, jobs.Items, 1)
}

func TestReviewFollowUpWaitsForParentStory(t *testing.T) {
	ctx := t.Context()
	story := keyedStory("1", "one", time.Now())
	tb := newMockTicketing(nil)
	k8s := fake.NewSimpleClientset()
	scmBackend := &commandReviewSCM{status: scm.PullRequest{State: "open", BranchName: "feature/fix", SourceRepoURL: story.RepoURL}}
	poller := reviewpoller.New(config.ReviewResponseConfig{}, nil, testLogger())
	cfg := testConfig()
	cfg.Engines.Default = "codex"
	r := NewReconciler(cfg, testLogger(), WithTicketing(tb), WithK8sClient(k8s),
		WithNamespace("test-ns"), WithJobBuilder(&mockJobBuilder{}), WithReviewPoller(poller), WithSCMBackend(scmBackend),
		WithEngine(&mockEngine{name: "codex"}))
	r.jobsRecovered.Store(true)
	require.NoError(t, r.ProcessTicket(ctx, story))
	poller.RequeueFollowUps([]reviewpoller.FollowUpRequest{{
		TicketID: story.ID, SourceRepoURL: story.RepoURL, PRURL: story.RepoURL + "/pull/1",
		EngineName: "codex", BranchName: "feature/fix",
		Comments: []reviewpoller.ClassifiedComment{{ReviewComment: scm.ReviewComment{ID: "1", Body: "Fix the bug"}}},
	}})

	require.NoError(t, r.reconcileOnce(ctx))
	jobs := k8s.BatchV1().Jobs("test-ns")
	list, err := jobs.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 1)

	job := list.Items[0]
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: "True"}}
	_, err = jobs.UpdateStatus(ctx, &job, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, r.reconcileOnce(ctx))
	require.NoError(t, r.reconcileOnce(ctx))
	require.NoError(t, r.ProcessTicket(ctx, story))
	list, err = jobs.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Len(t, list.Items, 2)
	assert.Equal(t, []string{story.ID}, tb.markedProgress)
}

func TestStoryCanRetryAfterJobBuildFailure(t *testing.T) {
	story := keyedStory("1", "one", time.Now())
	tb := newMockTicketing(nil)
	k8s := fake.NewSimpleClientset()
	builder := &mockJobBuilder{buildErr: errors.New("job build failed")}
	cfg := testConfig()
	cfg.Engines.Default = "codex"
	r := NewReconciler(cfg, testLogger(), WithTicketing(tb), WithK8sClient(k8s),
		WithNamespace("test-ns"), WithJobBuilder(builder), WithEngine(&mockEngine{name: "codex"}))

	require.Error(t, r.ProcessTicket(t.Context(), story))
	builder.buildErr = nil
	require.NoError(t, r.ProcessTicket(t.Context(), story))
	jobs, err := k8s.BatchV1().Jobs("test-ns").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Len(t, jobs.Items, 1)
}

func TestFollowUpReportsMissingParentField(t *testing.T) {
	backend := fetchingShortcut{mockTicketing: newMockTicketing(nil)}
	cfg := testConfig()
	cfg.Engines.Default = "codex"
	cfg.Concurrency.KeyFrom = &config.ConcurrencyKeySource{CustomField: "Use Case"}
	r := NewReconciler(cfg, testLogger(), WithTicketing(backend), WithEngine(&mockEngine{name: "codex"}))
	r.jobsRecovered.Store(true)

	r.admitFollowUps(t.Context(), []reviewpoller.FollowUpRequest{{
		TicketID: "1", PRURL: "https://github.com/org/repo/pull/2",
	}})

	require.Len(t, backend.comments["1"], 1)
	assert.Contains(t, backend.comments["1"][0], "Use Case")
	assert.Empty(t, r.pendingFollowUps)
}

func TestMissingConcurrencyFieldWarnsOnce(t *testing.T) {
	var logs bytes.Buffer
	cfg := testConfig()
	cfg.Concurrency.KeyFrom = &config.ConcurrencyKeySource{CustomField: "Use Case"}
	story := keyedStory("1", "", time.Now())
	r := NewReconciler(cfg, slog.New(slog.NewTextHandler(&logs, nil)),
		WithTicketing(newMockTicketing([]ticketing.Ticket{story})),
		WithK8sClient(fake.NewSimpleClientset()), WithNamespace("test-ns"))
	r.jobsRecovered.Store(true)

	require.NoError(t, r.reconcileOnce(t.Context()))
	require.NoError(t, r.reconcileOnce(t.Context()))
	assert.Equal(t, 1, strings.Count(logs.String(), "ticket has no concurrency key"))
}

func TestSQLiteCapacityWhenPollAndWebhookBothSeeFreeSlot(t *testing.T) {
	polled := keyedStory("1", "one", time.Now())
	webhookStory := keyedStory("2", "two", time.Now())
	backend := newMockTicketing([]ticketing.Ticket{polled})
	k8s := fake.NewSimpleClientset()
	builder := &heldJobBuilder{entered: make(chan struct{}), proceed: make(chan struct{})}
	cfg := testConfig()
	cfg.Engines.Default = "codex"
	cfg.GuardRails.MaxConcurrentJobs = 1
	cfg.Concurrency.KeyFrom = &config.ConcurrencyKeySource{CustomField: "Use Case"}
	store, err := taskrun.NewSQLiteStore(t.Context(), ":memory:", testLogger())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	r := NewReconciler(cfg, testLogger(), WithTicketing(backend), WithK8sClient(k8s),
		WithNamespace("test-ns"), WithJobBuilder(builder), WithTaskRunStore(store),
		WithEngine(&mockEngine{name: "codex"}))
	r.jobsRecovered.Store(true)

	pollDone := make(chan error, 1)
	go func() { pollDone <- r.reconcileOnce(t.Context()) }()
	<-builder.entered
	active := r.activeJobCount()
	// Enter at the webhook's ticket launch step to exercise SQLite without
	// the admission mutex serialising the two requests.
	webhookErr := r.ProcessTicket(t.Context(), webhookStory)
	close(builder.proceed)
	require.NoError(t, <-pollDone)
	require.NoError(t, webhookErr)

	assert.Zero(t, active, "the poll has claimed its slot but its Job is not yet tracked")
	jobs, err := k8s.BatchV1().Jobs("test-ns").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, len(jobs.Items))
	assert.Equal(t, []string{polled.ID}, backend.markedProgress)
}
