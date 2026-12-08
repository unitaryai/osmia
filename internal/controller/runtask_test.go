package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

// ticketDetails is the part of a ticket that every attempt of a run gives
// the engine.
type ticketDetails struct {
	title       string
	description string
	repoURL     string
	labels      []string
}

var (
	recordedDetails = ticketDetails{
		title:       "Review the change",
		description: "Read the merge request and report what it breaks.",
		repoURL:     "https://github.com/org/recorded",
		labels:      []string{"osmia", "review"},
	}
	cachedDetails = ticketDetails{
		title:       "Review the change (edited)",
		description: "Read the merge request and report what it breaks, then suggest fixes.",
		repoURL:     "https://github.com/org/cached",
		labels:      []string{"osmia", "review", "urgent"},
	}
)

const cachedTicketURL = "https://tickets.example.com/TICKET-1"

// TestRelaunchGivesEngineTheTicket checks that every path which starts
// another attempt of a run hands the engine the ticket's title, description,
// repository and labels, with the run's execution mode and checkout ref.
// The repository stays as recorded at launch. Other ticket fields come from
// the cache when present, or from the run after a restart.
// Without a repository a read_only run cannot build its execution spec, and
// without a description or repository a clone_push_mr run is treated as an
// api_read one.
func TestRelaunchGivesEngineTheTicket(t *testing.T) {
	paths := []struct {
		name   string
		launch func(r *Reconciler, tr *taskrun.TaskRun)
	}{
		{
			name: "retry",
			launch: func(r *Reconciler, tr *taskrun.TaskRun) {
				r.launchRetryJob(context.Background(), tr, "")
			},
		},
		{
			name: "engine fallback",
			launch: func(r *Reconciler, tr *taskrun.TaskRun) {
				r.launchFallbackJob(context.Background(), tr, "claude-code")
			},
		},
		{
			name: "continuation",
			launch: func(r *Reconciler, tr *taskrun.TaskRun) {
				r.launchContinuationJob(context.Background(), tr)
			},
		},
	}
	executions := []struct {
		name string
		mode engine.ExecutionMode
		ref  string
	}{
		{name: "clone_push_mr", mode: engine.ModeClonePushMR, ref: ""},
		{name: "read_only", mode: engine.ModeReadOnly, ref: readOnlyRef},
	}
	caches := []struct {
		name          string
		cached        bool
		want          ticketDetails
		wantTicketURL string
	}{
		{name: "ticket cached", cached: true, want: cachedDetails, wantTicketURL: cachedTicketURL},
		{name: "cache empty after restart", cached: false, want: recordedDetails, wantTicketURL: ""},
	}

	for _, path := range paths {
		for _, execution := range executions {
			for _, cache := range caches {
				t.Run(path.name+"/"+execution.name+"/"+cache.name, func(t *testing.T) {
					tr := retryingTaskRunWithFailedResult()
					recordTicketOnRun(tr, recordedDetails, execution.mode, execution.ref)
					r := relaunchReconciler(tr, fake.NewSimpleClientset())
					r.ticketCache = map[string]ticketing.Ticket{}
					if cache.cached {
						r.ticketCache[tr.TicketID] = ticketing.Ticket{
							ID:          tr.TicketID,
							Title:       cachedDetails.title,
							Description: cachedDetails.description,
							RepoURL:     cachedDetails.repoURL,
							Labels:      cachedDetails.labels,
							ExternalURL: cachedTicketURL,
						}
					}
					eng := &capturingEngine{mockEngine: mockEngine{name: "claude-code"}}
					r.engines["claude-code"] = eng

					path.launch(r, tr)

					require.NotEmpty(t, tr.JobName, "the new Job was not launched")
					want := cache.want
					want.repoURL = recordedDetails.repoURL
					assertTaskHasTicket(t, eng.lastTask, want)
					assert.Equal(t, cache.wantTicketURL, eng.lastTask.TicketURL)
					assert.Equal(t, execution.mode, eng.lastTask.ExecutionMode)
					assert.Equal(t, execution.ref, eng.lastTask.CheckoutRef)
					mode, err := eng.lastTask.ResolveExecutionMode()
					require.NoError(t, err)
					assert.Equal(t, execution.mode, mode)
				})
			}
		}
	}
}

// TestRetryPromptReplacesTicketDescription checks that a corrective prompt
// from diagnosis still replaces the ticket's description on a retry, while
// the rest of the ticket is kept.
func TestRetryPromptReplacesTicketDescription(t *testing.T) {
	tr := retryingTaskRunWithFailedResult()
	recordTicketOnRun(tr, recordedDetails, engine.ModeReadOnly, readOnlyRef)
	r := relaunchReconciler(tr, fake.NewSimpleClientset())
	r.ticketCache = map[string]ticketing.Ticket{}
	eng := &capturingEngine{mockEngine: mockEngine{name: "claude-code"}}
	r.engines["claude-code"] = eng

	r.launchRetryJob(context.Background(), tr, "Run the tests before reporting.")

	require.NotEmpty(t, tr.JobName, "the retry Job was not launched")
	assert.Equal(t, "Run the tests before reporting.", eng.lastTask.Description)
	assert.Equal(t, recordedDetails.title, eng.lastTask.Title)
	assert.Equal(t, recordedDetails.repoURL, eng.lastTask.RepoURL)
	assert.Equal(t, recordedDetails.labels, eng.lastTask.Labels)
}

// TestRecordTaskOnRunRecordsLabels checks that a launch records the task's
// labels on the run, as a copy, so later attempts keep them after a restart
// and nothing that changes the task's slice changes the run.
func TestRecordTaskOnRunRecordsLabels(t *testing.T) {
	labels := []string{"osmia", "review"}
	tr := taskrun.New("tr-1", "key-1", "TICKET-1", "claude-code")

	recordTaskOnRun(tr, engine.Task{Labels: labels})
	labels[0] = "changed"

	assert.Equal(t, []string{"osmia", "review"}, tr.TicketLabels)
}

func TestTaskForShadowRunUsesItsOwnTicket(t *testing.T) {
	tr := taskrun.New("tr-shadow", "shadow-key", "TICKET-1", "claude-code")
	tr.Shadow = true
	recordTaskOnRun(tr, engine.Task{
		Title:         recordedDetails.title,
		RepoURL:       recordedDetails.repoURL,
		TicketURL:     cachedTicketURL,
		ExecutionMode: engine.ModeReadOnly,
		CheckoutRef:   readOnlyRef,
	})
	tr.CallbackURL = "https://callbacks.example.com/results"
	r := NewReconciler(testConfig(), testLogger())
	r.ticketCache[tr.TicketID] = ticketing.Ticket{Title: "Live ticket"}
	r.ticketCache[ticketCacheKey(tr)] = ticketing.Ticket{Title: cachedDetails.title}

	assert.Equal(t, cachedDetails.title, r.taskForRun(tr).Title)
	delete(r.ticketCache, ticketCacheKey(tr))

	task := r.taskForRun(tr)
	assert.True(t, task.Shadow)
	assert.Empty(t, task.CallbackURL)
	assert.Equal(t, recordedDetails.title, task.Title)
	assert.Equal(t, recordedDetails.repoURL, task.RepoURL)
	assert.Equal(t, cachedTicketURL, task.TicketURL)
	assert.Equal(t, engine.ModeReadOnly, task.ExecutionMode)
	assert.Equal(t, readOnlyRef, task.CheckoutRef)
}

// recordTicketOnRun records ticket on tr as a launch with the given mode and
// ref would.
func recordTicketOnRun(tr *taskrun.TaskRun, ticket ticketDetails, mode engine.ExecutionMode, ref string) {
	recordTaskOnRun(tr, engine.Task{
		Title:         ticket.title,
		Description:   ticket.description,
		RepoURL:       ticket.repoURL,
		Labels:        ticket.labels,
		ExecutionMode: mode,
		CheckoutRef:   ref,
	})
}

func assertTaskHasTicket(t *testing.T, task engine.Task, want ticketDetails) {
	t.Helper()
	assert.Equal(t, want.title, task.Title)
	assert.Equal(t, want.description, task.Description)
	assert.Equal(t, want.repoURL, task.RepoURL)
	assert.Equal(t, want.labels, task.Labels)
}
