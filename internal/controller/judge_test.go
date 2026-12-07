package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/tournament"
	"github.com/unitaryai/osmia/pkg/engine"
)

func TestFailedJudgeJobDoesNotRelaunch(t *testing.T) {
	ctx := context.Background()
	tb := newMockTicketing(nil)
	tc := tournament.NewCoordinator(testLogger())
	k8s := fake.NewSimpleClientset()
	r := NewReconciler(testConfig(), testLogger(),
		WithEngine(&mockEngine{name: "aider"}), WithTicketing(tb), WithTournamentCoordinator(tc),
		WithK8sClient(k8s), WithNamespace("test-ns"), WithJobBuilder(&mockJobBuilder{}),
	)
	defer r.stopEarly()
	candidates := []string{"first", "second"}
	_, err := tc.StartTournament(ctx, "tournament", "ticket", candidates, tournament.TournamentConfig{JudgeEngine: "aider"})
	require.NoError(t, err)
	for _, id := range candidates {
		_, err := tc.OnCandidateComplete(ctx, "tournament", &tournament.CandidateResult{TaskRunID: id, Success: true})
		require.NoError(t, err)
	}
	r.launchJudge(ctx, "tournament")
	judge := r.taskRuns["ticket-judge"]
	require.NotNil(t, judge)
	require.Less(t, judge.RetryCount, judge.MaxRetries)
	jobs := k8s.BatchV1().Jobs("test-ns")
	job, err := jobs.Get(ctx, judge.JobName, metav1.GetOptions{})
	require.NoError(t, err)
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Message: "judge job failed"}}
	_, err = jobs.UpdateStatus(ctx, job, metav1.UpdateOptions{})
	require.NoError(t, err)

	r.checkRunningJobs(ctx)

	assert.Equal(t, taskrun.StateFailed, judge.State)
	assert.Equal(t, tournament.StateCancelled, tc.GetTournament("tournament").State)
	assert.Equal(t, []string{"ticket"}, tb.markedFailed)
	remaining, err := jobs.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Len(t, remaining.Items, 1, "the failed judge Job must be the only Job")
}

func TestJudgeCompletionRequiresDecision(t *testing.T) {
	for _, tt := range []struct {
		name, winner string
		result       *engine.TaskResult
	}{
		{name: "missing winner", result: &engine.TaskResult{Success: true, Summary: `{"reasoning":"no winner"}`}},
		{name: "out-of-range winner", result: &engine.TaskResult{Success: true, Summary: `{"winner_index":2}`}},
		{name: "failed result", result: &engine.TaskResult{Summary: `{"winner_index":0}`}},
		{name: "explicit zero", result: &engine.TaskResult{Success: true, Summary: `{"winner_index":0}`}, winner: "first"},
		{
			name: "structured winner with prose summary",
			result: &engine.TaskResult{
				Success:       true,
				Summary:       "The second candidate has better test coverage.",
				RawStructured: []byte(`{"success":true,"summary":"The second candidate has better test coverage.","winner_index":1}`),
			},
			winner: "second",
		},
		{
			name: "invalid structured winner",
			result: &engine.TaskResult{
				Success:       true,
				Summary:       "The second candidate has better test coverage.",
				RawStructured: []byte(`{"success":true,"summary":"The second candidate has better test coverage.","winner_index":"1"}`),
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			tb := newMockTicketing(nil)
			tc := tournament.NewCoordinator(testLogger())
			r := NewReconciler(testConfig(), testLogger(), WithTicketing(tb), WithTournamentCoordinator(tc))
			defer r.stopEarly()
			tr := taskrun.New("judge", "ticket-judge", "ticket", "claude-code")
			tr.CurrentEngine, tr.Result = "claude-code", tt.result
			require.NoError(t, tr.Transition(taskrun.StateRunning))
			r.taskRunRole[tr.ID], r.taskRunToTournament[tr.ID] = "judge", "tournament"
			_, err := tc.StartTournament(ctx, "tournament", tr.TicketID, []string{"first", "second"}, tournament.TournamentConfig{})
			require.NoError(t, err)
			for _, id := range []string{"first", "second"} {
				_, err = tc.OnCandidateComplete(ctx, "tournament", &tournament.CandidateResult{TaskRunID: id, Success: true})
				require.NoError(t, err)
			}
			_, err = tc.BeginJudging(ctx, "tournament", tr.ID)
			require.NoError(t, err)

			r.handleJobComplete(ctx, tr)

			tournamentRun := tc.GetTournament("tournament")
			assert.Equal(t, tt.winner, tournamentRun.WinnerTaskRunID)
			if tt.winner == "" {
				assert.Equal(t, taskrun.StateFailed, tr.State)
				assert.Equal(t, tournament.StateCancelled, tournamentRun.State)
				assert.Empty(t, tb.markedComplete)
				assert.Equal(t, []string{tr.TicketID}, tb.markedFailed)
				return
			}
			assert.Equal(t, taskrun.StateSucceeded, tr.State)
			assert.Equal(t, []string{tr.TicketID}, tb.markedComplete)
		})
	}
}
