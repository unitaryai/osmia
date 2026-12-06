package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/claudecode"
	"github.com/unitaryai/osmia/pkg/engine/command"
	"github.com/unitaryai/osmia/pkg/plugin/scm"
)

const (
	reviewTestRepo = "https://gitlab.com/team/repo"
	reviewTestMR   = reviewTestRepo + "/-/merge_requests/7"
)

func TestReviewFollowUpUsesEarliestTaskRun(t *testing.T) {
	for _, tt := range []struct {
		name, laterEngine, laterRepo               string
		otherTicket, conflictsWithHistory, wantJob bool
	}{
		{name: "earliest run supplies the origin when engines agree", laterEngine: "claude-code", wantJob: true},
		{name: "conflicting runs for one ticket", laterEngine: "command", laterRepo: reviewTestRepo},
		{name: "conflicting runs across tickets", laterEngine: "command", laterRepo: reviewTestRepo, otherTicket: true},
		{name: "stored engine conflicts with recorded history", conflictsWithHistory: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := taskrun.NewMemoryStore()
			origin := succeeded("first", reviewTestMR, time.Now().Add(-time.Minute))
			origin.RepoURL, origin.ResultEngine = reviewTestRepo, "claude-code"
			if tt.conflictsWithHistory {
				origin.MergeRequestEngines = map[string]string{reviewTestMR: "command"}
			}
			require.NoError(t, store.Save(ctx, origin))
			if tt.laterEngine != "" {
				later := succeeded("later", reviewTestMR, time.Now())
				later.RepoURL, later.ResultEngine = tt.laterRepo, tt.laterEngine
				if tt.otherTicket {
					later.TicketID = "T-2"
				}
				require.NoError(t, store.Save(ctx, later))
			}
			client := fake.NewSimpleClientset()
			r := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store),
				WithEngine(&mockEngine{name: "claude-code"}), WithEngine(commandEngine()),
				WithJobBuilder(jobbuilder.NewJobBuilder("test-ns")), WithK8sClient(client), WithNamespace("test-ns"))
			defer r.stopEarly()
			r.processFollowUpTask(ctx, reviewpoller.FollowUpRequest{
				PRURL: reviewTestMR, TicketID: origin.TicketID, RepoURL: reviewTestRepo,
				SourceRepoURL: reviewTestRepo, BranchName: "actual", OriginalTitle: "Fix",
			})
			jobs, err := client.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			if tt.wantJob {
				require.Len(t, jobs.Items, 1)
				assert.Equal(t, "claude-code", jobs.Items[0].Labels["osmia.io/engine"])
			} else {
				assert.True(t, len(jobs.Items) == 0, "declined follow-ups must not create a job")
			}
		})
	}
}

func TestReviewFollowUpRejectsOversizedTransport(t *testing.T) {
	for _, tt := range []struct {
		name        string
		engine      engine.ExecutionEngine
		description string
		body        string
		annotations map[string]string
	}{
		{name: "rendered prompt", engine: claudecode.New(), description: strings.Repeat("a", 119*1024), body: "fix the issue"},
		{
			name: "aggregate pod annotations", engine: commandEngine(), body: "fix the issue " + strings.Repeat("a", 30*1024),
			annotations: map[string]string{"other.example/annotation": strings.Repeat("a", 230*1024)},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := taskrun.NewMemoryStore()
			origin := succeeded("origin", reviewTestMR, time.Now().Add(-time.Minute))
			origin.RepoURL, origin.ResultEngine, origin.TicketDescription = reviewTestRepo, tt.engine.Name(), tt.description
			require.NoError(t, store.Save(ctx, origin))
			backend := &commandReviewSCM{
				status:   scm.PullRequest{State: "open", BranchName: "actual", SourceRepoURL: reviewTestRepo},
				comments: []scm.ReviewComment{{ID: "1", Author: "reviewer", Body: tt.body, Created: time.Now()}},
			}
			poller := reviewpoller.New(config.ReviewResponseConfig{}, reviewpoller.NewRuleBasedClassifier(nil), testLogger()).WithSCMBackend(backend)
			client := fake.NewSimpleClientset()
			r := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store), WithEngine(tt.engine),
				WithJobBuilder(jobbuilder.NewJobBuilder("test-ns", jobbuilder.WithPodAnnotations(tt.annotations))),
				WithK8sClient(client), WithNamespace("test-ns"), WithTicketing(newMockTicketing(nil)), WithReviewPoller(poller))
			defer r.stopEarly()

			r.restoreReviewTracking(ctx)
			poller.PollOnce(ctx)
			require.NoError(t, r.reconcileOnce(ctx))
			jobs, err := client.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			assert.True(t, len(jobs.Items) == 0, "declined follow-ups must not create a job")
			runs, err := store.List(ctx)
			require.NoError(t, err)
			require.Len(t, runs, 1, "declining oversized input must not leave a pending task run")
		})
	}
}

func TestReviewFollowUpValidatesBeforeAcknowledging(t *testing.T) {
	for _, tt := range []struct {
		name, branch, sourceRepo string
		attempts                 []string
		retry                    bool
	}{
		{name: "missing branch", sourceRepo: reviewTestRepo, retry: true},
		{name: "missing source repo", branch: "actual", retry: true},
		{name: "fork", branch: "actual", sourceRepo: "https://gitlab.com/fork/repo"},
		{name: "ambiguous provenance", branch: "actual", sourceRepo: reviewTestRepo, attempts: []string{"codex", command.Name}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := taskrun.NewMemoryStore()
			origin := succeeded("origin", reviewTestMR, time.Now().Add(-time.Minute))
			origin.RepoURL, origin.EngineAttempts = reviewTestRepo, tt.attempts
			origin.Engine, origin.CurrentEngine = command.Name, command.Name
			require.NoError(t, store.Save(ctx, origin))
			comment := scm.ReviewComment{ID: "1", Author: "reviewer", Body: "fix the error handling", Created: time.Now()}
			backend := &commandReviewSCM{
				status:   scm.PullRequest{State: "open", BranchName: tt.branch, SourceRepoURL: tt.sourceRepo},
				comments: []scm.ReviewComment{comment},
			}
			cfg := config.ReviewResponseConfig{ReplyToComments: true, MaxFollowUpJobs: 1}
			poller := reviewpoller.New(cfg, reviewpoller.NewRuleBasedClassifier(nil), testLogger()).WithSCMBackend(backend)
			r := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store), WithEngine(commandEngine()), WithReviewPoller(poller))
			defer r.stopEarly()
			r.restoreReviewTracking(ctx)

			poller.PollOnce(ctx)
			assert.Empty(t, poller.DrainFollowUps())
			assert.Empty(t, backend.replies)

			backend.status.BranchName, backend.status.SourceRepoURL = "actual", reviewTestRepo
			origin.ResultEngine = command.Name
			wantID := comment.ID
			if !tt.retry {
				comment.ID = "2"
				backend.comments = append(backend.comments, comment)
				wantID = comment.ID
			}
			poller.PollOnce(ctx)
			requests := poller.DrainFollowUps()
			require.Len(t, requests, 1, "declining a request must not spend the follow-up slot")
			require.Len(t, requests[0].Comments, 1)
			assert.Equal(t, wantID, requests[0].Comments[0].ID)
			assert.Equal(t, []string{wantID}, backend.replies)
		})
	}
}
