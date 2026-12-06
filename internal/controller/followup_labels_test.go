package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/plugin/scm"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

func TestReviewFollowUpKeepsOriginalProfileLabelsAfterRecovery(t *testing.T) {
	ctx := context.Background()
	const repoURL = "https://gitlab.com/team/repo"
	const mrURL = repoURL + "/-/merge_requests/7"
	wantLabels := []string{"osmia-plugins:build", "lang:go"}
	ticket := ticketing.Ticket{
		ID: "T-1", Title: "Fix review", RepoURL: repoURL,
		Labels: append([]string(nil), wantLabels...),
	}
	store, err := taskrun.NewSQLiteStore(ctx, ":memory:", testLogger())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	original := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store),
		WithEngine(&recordingEngine{name: "claude-code"}), WithJobBuilder(&mockJobBuilder{}),
		WithTicketing(newMockTicketing(nil)))
	defer original.stopEarly()
	require.NoError(t, original.ProcessTicket(ctx, ticket))
	tr, ok := original.GetTaskRun("T-1-1")
	require.True(t, ok)
	ticket.Labels[0] = "osmia-plugins:changed"
	recordAttemptResult(tr, &engine.TaskResult{Success: true, MergeRequestURL: mrURL, BranchName: "feature/widget"})
	original.handleJobComplete(ctx, tr)

	backend := &commandReviewSCM{
		status:   scm.PullRequest{State: "open", BranchName: "feature/widget", SourceRepoURL: repoURL},
		comments: []scm.ReviewComment{{ID: "1", Author: "reviewer", Body: "fix the error handling", Created: time.Now()}},
	}
	poller := reviewpoller.New(config.ReviewResponseConfig{}, reviewpoller.NewRuleBasedClassifier(nil), testLogger()).WithSCMBackend(backend)
	eng := &recordingEngine{name: "claude-code"}
	recovered := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store), WithReviewPoller(poller),
		WithEngine(eng), WithJobBuilder(&mockJobBuilder{}), WithSCMBackend(backend),
		WithK8sClient(fake.NewSimpleClientset()))
	defer recovered.stopEarly()

	recovered.restoreReviewTracking(ctx)
	poller.PollOnce(ctx)
	requests := poller.DrainFollowUps()
	require.Len(t, requests, 1)
	assert.Equal(t, wantLabels, eng.lastTask.Labels, "preflight uses the original profile without a ticket cache")

	recovered.ticketCache[ticket.ID] = ticket
	recovered.processFollowUpTask(ctx, requests[0])
	require.Equal(t, 2, eng.buildCalled)
	assert.Equal(t, "feature/widget", eng.lastTask.PriorBranchName)
	assert.Equal(t, wantLabels, eng.lastTask.Labels, "dispatch uses the verified profile after the cache changes")
}

func TestReviewFollowUpDeclinesUnverifiedOrigin(t *testing.T) {
	const repo = "https://gitlab.com/team/repo"
	const mr = repo + "/-/merge_requests/7"
	for _, tt := range []struct {
		name, branch, sourceRepo, ticketRepo string
		attempts                             []string
	}{
		{name: "SCM omits branch", sourceRepo: repo},
		{name: "SCM omits source repository", branch: "actual"},
		{name: "source is a fork", branch: "actual", sourceRepo: "https://gitlab.com/fork/repo"},
		{name: "head is not the recorded branch", branch: "different", sourceRepo: repo},
		{name: "source differs from the ticket repository", branch: "actual", sourceRepo: repo, ticketRepo: "https://gitlab.com/other/repo"},
		{name: "legacy run switched engines", branch: "actual", sourceRepo: repo, attempts: []string{"codex", "claude-code"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := taskrun.NewMemoryStore()
			origin := succeeded("origin", mr, time.Now())
			origin.RepoURL, origin.Result.BranchName = repo, "actual"
			if tt.ticketRepo != "" {
				origin.RepoURL = tt.ticketRepo
			}
			origin.EngineAttempts = tt.attempts
			require.NoError(t, store.Save(ctx, origin))
			k8s := fake.NewSimpleClientset()
			r := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store), WithEngine(&recordingEngine{name: "claude-code"}),
				WithK8sClient(k8s), WithJobBuilder(&mockJobBuilder{}), WithNamespace("test-ns"))
			defer r.stopEarly()

			req := reviewpoller.FollowUpRequest{
				PRURL: mr, TicketID: origin.TicketID,
				RepoURL: origin.RepoURL, BranchName: tt.branch, SourceRepoURL: tt.sourceRepo,
			}
			_, err := r.validateReviewFollowUp(ctx, &req)
			require.Error(t, err)
			r.processFollowUpTask(ctx, req)
			assert.Empty(t, k8s.Actions())
			runs, err := store.List(ctx)
			require.NoError(t, err)
			require.Len(t, runs, 1, "declined follow-ups must not create a pending run")
		})
	}
}

func TestResultEngineKeepsFirstReporterForEachMR(t *testing.T) {
	const firstMR = "https://gitlab.com/team/repo/-/merge_requests/7"
	const secondMR = "https://gitlab.com/team/repo/-/merge_requests/8"
	tr := taskrun.New("origin", "key", "ticket", "claude-code")
	for _, step := range []struct{ engineName, mrURL, wantEngine string }{
		{"claude-code", firstMR, "claude-code"},
		{"codex", firstMR, "claude-code"},
		{"codex", secondMR, "codex"},
		{"aider", firstMR, "claude-code"},
	} {
		tr.CurrentEngine = step.engineName
		recordAttemptResult(tr, &engine.TaskResult{MergeRequestURL: step.mrURL})
		assert.Equal(t, step.wantEngine, tr.ResultEngine)
		clearPreviousAttemptResult(tr)
	}

	recordAttemptResult(tr, &engine.TaskResult{MergeRequestURL: secondMR})
	recordAttemptResult(tr, &engine.TaskResult{Success: true})
	assert.Equal(t, firstMR, completedResult(tr).MergeRequestURL)
	assert.Equal(t, "claude-code", tr.ResultEngine, "a result without an MR inherits the previous MR's provenance")
}
