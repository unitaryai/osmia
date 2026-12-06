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
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

// TestProcessFollowUpTaskCarriesParentLabels checks that a review follow-up
// keeps the parent ticket's labels. The engine chooses plugin profiles from
// them, so without them a follow-up would lose the plugins the original task
// ran with.
func TestProcessFollowUpTaskCarriesParentLabels(t *testing.T) {
	eng := &recordingEngine{name: "claude-code"}
	r := NewReconciler(&config.Config{}, testLogger(),
		WithEngine(eng),
		WithJobBuilder(&mockJobBuilder{}),
		WithK8sClient(fake.NewSimpleClientset()),
		WithNamespace("test-ns"),
	)
	r.ticketCache["sc-1"] = ticketing.Ticket{ID: "sc-1", Labels: []string{"osmia-plugins:build", "lang:go"}}

	const prURL = "https://github.com/example/repo/pull/7"
	origin := succeeded("origin", prURL, time.Now())
	origin.TicketID = "sc-1"
	origin.RepoURL = "https://github.com/example/repo"
	require.NoError(t, r.taskRunStore.Save(context.Background(), origin))
	req := reviewpoller.FollowUpRequest{
		TicketID:      "sc-1",
		OriginalTitle: "Add a widget",
		RepoURL:       "https://github.com/example/repo",
		PRURL:         prURL,
		BranchName:    "feature/widget",
		SourceRepoURL: origin.RepoURL,
	}
	_, err := r.validateReviewFollowUp(context.Background(), &req)
	require.NoError(t, err)
	r.processFollowUpTask(context.Background(), req)

	require.NotZero(t, eng.buildCalled)
	assert.Equal(t, "feature/widget", eng.lastTask.PriorBranchName)
	assert.Equal(t, []string{"osmia-plugins:build", "lang:go"}, eng.lastTask.Labels)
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
		{name: "source differs from the ticket repository", branch: "actual", sourceRepo: repo, ticketRepo: "https://gitlab.com/other/repo"},
		{name: "legacy run switched engines", branch: "actual", sourceRepo: repo, attempts: []string{"codex", "claude-code"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := taskrun.NewMemoryStore()
			origin := succeeded("origin", mr, time.Now())
			origin.RepoURL, origin.Result.BranchName = repo, "stored"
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
