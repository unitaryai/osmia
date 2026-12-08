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
	cfg := testConfig()
	cfg.ReviewResponse.Enabled = true
	recovered := NewReconciler(cfg, testLogger(), WithTaskRunStore(store), WithReviewPoller(poller),
		WithEngine(eng), WithJobBuilder(&mockJobBuilder{}), WithSCMBackend(backend),
		WithK8sClient(fake.NewSimpleClientset()))
	defer recovered.stopEarly()

	recovered.restoreReviewTracking(ctx)
	poller.PollOnce(ctx)
	requests := poller.DrainFollowUps()
	require.Len(t, requests, 1)

	recovered.ticketCache[ticket.ID] = ticket
	recovered.processFollowUpTask(ctx, requests[0])
	require.Equal(t, 1, eng.buildCalled)
	assert.Equal(t, "feature/widget", eng.lastTask.PriorBranchName)
	assert.Equal(t, wantLabels, eng.lastTask.Labels, "dispatch uses the verified profile after the cache changes")
}

func TestProcessFollowUpTaskCarriesParentLabels(t *testing.T) {
	fixture := newReviewFixture(t, config.ReviewResponseConfig{})
	origin, err := fixture.store.Get(fixture.ctx, "origin")
	require.NoError(t, err)
	origin.TicketLabels = []string{"osmia-plugins:build", "lang:go"}
	require.NoError(t, fixture.store.Save(fixture.ctx, origin))
	fixture.reconciler.ticketCache[origin.TicketID] = ticketing.Ticket{
		ID: origin.TicketID, Labels: origin.TicketLabels,
	}

	fixture.feedback("Please fix the error handling.")
	fixture.pollAndReconcile()

	require.Equal(t, 1, fixture.engine.buildCalled)
	assert.Equal(t, origin.TicketLabels, fixture.engine.lastTask.Labels)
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

// TestProcessFollowUpTaskRecordsTask checks that a review follow-up records
// its task on the run, so a retry or fallback, which starts from the run,
// keeps the repository, prompt and labels. The run's synthetic ticket ID has
// no ticket cache entry to supply them.
func TestProcessFollowUpTaskRecordsTask(t *testing.T) {
	ctx := context.Background()
	backend := &commandReviewSCM{
		status: scm.PullRequest{State: "open", BranchName: "feature/widget", SourceRepoURL: reviewTestRepo},
	}
	r := NewReconciler(&config.Config{}, testLogger(),
		WithEngine(&recordingEngine{name: "claude-code"}),
		WithJobBuilder(&mockJobBuilder{}),
		WithK8sClient(fake.NewSimpleClientset()),
		WithNamespace("test-ns"),
		WithSCMBackend(backend),
	)
	defer r.stopEarly()

	req := reviewpoller.FollowUpRequest{
		TicketID:            "sc-1",
		OriginalTitle:       "Add a widget",
		OriginalDescription: "Build the widget.",
		SourceRepoURL:       reviewTestRepo,
		PRURL:               reviewTestMR,
		BranchName:          "feature/widget",
		EngineName:          "claude-code",
		Labels:              []string{"osmia-plugins:build"},
		Comments: []reviewpoller.ClassifiedComment{
			{ReviewComment: scm.ReviewComment{ID: "1", Body: "Address the review comments."}},
		},
	}
	require.True(t, r.processFollowUpTask(ctx, req))

	runs, err := r.taskRunStore.List(ctx)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	followUp := runs[0]
	delete(r.ticketCache, followUp.TicketID)
	retry := r.taskForRun(followUp)
	assert.Equal(t, reviewTestRepo, retry.RepoURL)
	assert.Equal(t, "Add a widget [review follow-up]", retry.Title)
	assert.Equal(t, req.Description(), retry.Description)
	assert.Equal(t, []string{"osmia-plugins:build"}, retry.Labels)
}
