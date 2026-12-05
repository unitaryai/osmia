package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/tournament"
	"github.com/unitaryai/osmia/pkg/engine"
)

func TestJudgeCompletionRequiresDecision(t *testing.T) {
	for _, tt := range []struct {
		name, winner string
		result       *engine.TaskResult
	}{
		{name: "missing result"},
		{name: "missing winner", result: &engine.TaskResult{Success: true, Summary: `{"reasoning":"no winner"}`}},
		{name: "invalid decision", result: &engine.TaskResult{Success: true, Summary: "no JSON"}},
		{name: "out-of-range winner", result: &engine.TaskResult{Success: true, Summary: `{"winner_index":2}`}},
		{name: "failed result", result: &engine.TaskResult{Summary: `{"winner_index":0}`}},
		{name: "explicit zero", result: &engine.TaskResult{Success: true, Summary: `{"winner_index":0}`}, winner: "first"},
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
