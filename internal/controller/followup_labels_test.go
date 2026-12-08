package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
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

	r.processFollowUpTask(context.Background(), reviewpoller.FollowUpRequest{
		TicketID:      "sc-1",
		OriginalTitle: "Add a widget",
		RepoURL:       "https://github.com/example/repo",
		PRURL:         "https://github.com/example/repo/pull/7",
	})

	require.Equal(t, 1, eng.buildCalled)
	assert.Equal(t, []string{"osmia-plugins:build", "lang:go"}, eng.lastTask.Labels)
}

// TestProcessFollowUpTaskRecordsTask checks that a review follow-up records
// its task on the run, so a retry or fallback, which starts from the run,
// keeps the repository, prompt and labels. The run's synthetic ticket ID has
// no ticket cache entry to supply them.
func TestProcessFollowUpTaskRecordsTask(t *testing.T) {
	r := NewReconciler(&config.Config{}, testLogger(),
		WithEngine(&recordingEngine{name: "claude-code"}),
		WithJobBuilder(&mockJobBuilder{}),
		WithK8sClient(fake.NewSimpleClientset()),
		WithNamespace("test-ns"),
	)
	r.ticketCache["sc-1"] = ticketing.Ticket{ID: "sc-1", Labels: []string{"osmia-plugins:build"}}

	r.processFollowUpTask(context.Background(), reviewpoller.FollowUpRequest{
		TicketID:            "sc-1",
		OriginalTitle:       "Add a widget",
		EnrichedDescription: "Address the review comments.",
		RepoURL:             "https://github.com/example/repo",
		PRURL:               "https://github.com/example/repo/pull/7",
	})

	var followUp *taskrun.TaskRun
	for _, tr := range r.taskRuns {
		followUp = tr
	}
	require.NotNil(t, followUp)
	retry := r.taskForRun(followUp)
	assert.Equal(t, "https://github.com/example/repo", retry.RepoURL)
	assert.Equal(t, "Add a widget [review follow-up]", retry.Title)
	assert.Equal(t, "Address the review comments.", retry.Description)
	assert.Equal(t, []string{"osmia-plugins:build"}, retry.Labels)
}
