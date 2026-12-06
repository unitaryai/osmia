package controller

import (
	"context"
	"errors"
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
		{name: "different tickets with the same engine", laterEngine: "claude-code", laterRepo: reviewTestRepo, otherTicket: true},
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
				later.Engine, later.CurrentEngine = tt.laterEngine, tt.laterEngine
				if tt.otherTicket {
					later.TicketID = "T-2"
				}
				require.NoError(t, store.Save(ctx, later))
			}
			client := fake.NewSimpleClientset()
			backend := &commandReviewSCM{status: scm.PullRequest{State: "open", BranchName: "actual", SourceRepoURL: reviewTestRepo, HeadSHA: "head"}}
			r := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store), WithSCMBackend(backend),
				WithEngine(&mockEngine{name: "claude-code"}), WithEngine(commandEngine()),
				WithJobBuilder(jobbuilder.NewJobBuilder("test-ns")), WithK8sClient(client), WithNamespace("test-ns"))
			defer r.stopEarly()
			req := reviewpoller.FollowUpRequest{
				PRURL: reviewTestMR, TicketID: origin.TicketID, RepoURL: reviewTestRepo,
				SourceRepoURL: reviewTestRepo, BranchName: "actual", OriginalTitle: "Fix",
				Comments: []reviewpoller.ClassifiedComment{{ReviewComment: scm.ReviewComment{ID: "1", Body: "fix this"}}},
			}
			_, err := r.validateReviewFollowUp(ctx, &req)
			if tt.wantJob {
				require.NoError(t, err)
				r.processFollowUpTask(ctx, req)
			} else {
				require.Error(t, err)
			}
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
			origin.Engine, origin.CurrentEngine = tt.engine.Name(), tt.engine.Name()
			require.NoError(t, store.Save(ctx, origin))
			backend := &commandReviewSCM{
				status:   scm.PullRequest{State: "open", BranchName: "actual", SourceRepoURL: reviewTestRepo, HeadSHA: "head"},
				comments: []scm.ReviewComment{{ID: "1", Author: "reviewer", Body: tt.body, Created: time.Now()}},
			}
			poller := reviewpoller.New(config.ReviewResponseConfig{ReplyToComments: true, MaxFollowUpJobs: 1}, reviewpoller.NewRuleBasedClassifier(nil), testLogger()).WithSCMBackend(backend)
			client := fake.NewSimpleClientset()
			r := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store), WithEngine(tt.engine),
				WithJobBuilder(jobbuilder.NewJobBuilder("test-ns", jobbuilder.WithPodAnnotations(tt.annotations))),
				WithK8sClient(client), WithNamespace("test-ns"), WithTicketing(newMockTicketing(nil)), WithReviewPoller(poller), WithSCMBackend(backend))
			defer r.stopEarly()

			r.restoreReviewTracking(ctx)
			poller.PollOnce(ctx)
			assert.Empty(t, backend.replies)
			require.NoError(t, r.reconcileOnce(ctx))
			jobs, err := client.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			assert.True(t, len(jobs.Items) == 0, "declined follow-ups must not create a job")
			runs, err := store.List(ctx)
			require.NoError(t, err)
			require.Len(t, runs, 1, "declining oversized input must not leave a pending task run")

			origin.TicketDescription = "Original task"
			backend.comments = append(backend.comments, scm.ReviewComment{
				ID: "2", Author: "reviewer", Body: "fix the second issue", Created: time.Now(),
			})
			poller.PollOnce(ctx)
			requests := poller.DrainFollowUps()
			require.Len(t, requests, 1, "declining oversized input must leave the slot for the next batch")
			require.Len(t, requests[0].Comments, 1)
			assert.Equal(t, "2", requests[0].Comments[0].ID)
			assert.Empty(t, backend.replies)

			// Exercise the launch-time backstop after an input changes between
			// preflight and Job creation.
			if tt.annotations != nil {
				tt.annotations["other.example/later"] = strings.Repeat("a", 30*1024)
			} else {
				requests[0].Comments[0].Body = strings.Repeat("a", 120*1024)
			}
			r.processFollowUpTask(ctx, requests[0])
			jobs, err = client.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			assert.True(t, len(jobs.Items) == 0, "the launch backstop must decline the oversized input")
			runs, err = store.List(ctx)
			require.NoError(t, err)
			require.Len(t, runs, 1)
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
			r := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store), WithEngine(commandEngine()),
				WithJobBuilder(jobbuilder.NewJobBuilder("test-ns")), WithReviewPoller(poller), WithSCMBackend(backend))
			defer r.stopEarly()
			r.restoreReviewTracking(ctx)

			poller.PollOnce(ctx)
			assert.Empty(t, poller.DrainFollowUps())
			assert.Empty(t, backend.replies)

			backend.status.BranchName, backend.status.SourceRepoURL = "actual", reviewTestRepo
			origin.ResultEngine = command.Name
			origin.MergeRequestEngines = map[string]string{reviewTestMR: command.Name}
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
			assert.Empty(t, backend.replies, "acknowledgement is deferred until launch")
		})
	}
}

func TestReviewFollowUpPollUsesVerifiedOriginMetadata(t *testing.T) {
	ctx := context.Background()
	store := &reviewReadStore{MemoryStore: taskrun.NewMemoryStore()}
	origin := succeeded("first", reviewTestMR, time.Now().Add(-time.Minute))
	origin.RepoURL, origin.TicketTitle, origin.TicketDescription = reviewTestRepo, "First title", "First description"
	later := succeeded("later", reviewTestMR, time.Now())
	later.RepoURL, later.TicketTitle, later.TicketDescription = reviewTestRepo+".git", "Later title", "Later description"
	require.NoError(t, store.Save(ctx, origin))
	require.NoError(t, store.Save(ctx, later))
	backend := &commandReviewSCM{
		status:   scm.PullRequest{State: "open", BranchName: "actual", SourceRepoURL: reviewTestRepo, HeadSHA: "head"},
		comments: []scm.ReviewComment{{ID: "1", Author: "reviewer", Body: "fix the error handling", Created: time.Now()}},
	}
	poller := reviewpoller.New(config.ReviewResponseConfig{}, reviewpoller.NewRuleBasedClassifier(nil), testLogger()).WithSCMBackend(backend)
	client := fake.NewSimpleClientset()
	eng := &recordingEngine{name: "claude-code"}
	r := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store), WithEngine(eng),
		WithJobBuilder(jobbuilder.NewJobBuilder("test-ns")), WithK8sClient(client), WithNamespace("test-ns"), WithReviewPoller(poller), WithSCMBackend(backend))
	defer r.stopEarly()

	r.restoreReviewTracking(ctx)
	poller.PollOnce(ctx)
	requests := poller.DrainFollowUps()
	require.Len(t, requests, 1)
	req := requests[0]
	assert.Equal(t, origin.TicketID, req.TicketID)
	assert.Equal(t, origin.Engine, req.EngineName)
	assert.Equal(t, origin.TicketTitle, req.OriginalTitle)
	assert.Equal(t, origin.TicketDescription, req.OriginalDescription)
	assert.Equal(t, origin.RepoURL, req.RepoURL)
	assert.Contains(t, req.Description(), origin.TicketDescription)
	assert.NotContains(t, req.Description(), later.TicketDescription)

	// The accepted request keeps its verified origin metadata for dispatch.
	origin.TicketTitle = "Changed title"
	origin.ResultEngine = command.Name
	r.processFollowUpTask(ctx, req)
	jobs, err := client.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.True(t, len(jobs.Items) == 1, "dispatch must not read the TaskRun store again")
	assert.Equal(t, "claude-code", jobs.Items[0].Labels["osmia.io/engine"])
	assert.Equal(t, "First title [review follow-up]", eng.lastTask.Title)
	assert.Equal(t, "actual", eng.lastTask.PriorBranchName)
}

func TestReviewFollowUpRejectsConflictingLegacyEngine(t *testing.T) {
	for _, tt := range []struct {
		name                  string
		attempts              []string
		resultEngine          string
		engine, currentEngine string
	}{
		{name: "same as an attempted engine but ambiguous", attempts: []string{"claude-code", command.Name}, resultEngine: command.Name},
		{name: "disagrees with engine fields", resultEngine: command.Name},
		{name: "single recorded attempt differs from configured engine", attempts: []string{command.Name}, engine: "claude-code", currentEngine: command.Name},
		{name: "single recorded attempt differs from current engine", attempts: []string{command.Name}, engine: command.Name, currentEngine: "claude-code"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := taskrun.NewMemoryStore()
			origin := succeeded("origin", reviewTestMR, time.Now())
			if tt.engine != "" {
				origin.Engine, origin.CurrentEngine = tt.engine, tt.currentEngine
			}
			origin.RepoURL, origin.ResultEngine, origin.EngineAttempts = reviewTestRepo, tt.resultEngine, tt.attempts
			require.NoError(t, store.Save(ctx, origin))
			backend := &commandReviewSCM{
				status:   scm.PullRequest{State: "open", BranchName: "actual", SourceRepoURL: reviewTestRepo, HeadSHA: "head"},
				comments: []scm.ReviewComment{{ID: "1", Author: "reviewer", Body: "fix the error handling", Created: time.Now()}},
			}
			poller := reviewpoller.New(config.ReviewResponseConfig{ReplyToComments: true}, reviewpoller.NewRuleBasedClassifier(nil), testLogger()).WithSCMBackend(backend)
			r := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store), WithEngine(commandEngine()),
				WithJobBuilder(jobbuilder.NewJobBuilder("test-ns")), WithReviewPoller(poller), WithSCMBackend(backend))
			defer r.stopEarly()
			r.restoreReviewTracking(ctx)
			poller.PollOnce(ctx)
			assert.Empty(t, poller.DrainFollowUps())
			assert.Empty(t, backend.replies)
		})
	}
}

func TestReviewFollowUpRetriesStoreReadFailure(t *testing.T) {
	ctx := context.Background()
	store := &reviewReadStore{MemoryStore: taskrun.NewMemoryStore()}
	origin := succeeded("origin", reviewTestMR, time.Now())
	origin.RepoURL = reviewTestRepo
	origin.CurrentEngine = origin.Engine
	require.NoError(t, store.Save(ctx, origin))
	backend := &commandReviewSCM{
		status:   scm.PullRequest{State: "open", BranchName: "actual", SourceRepoURL: reviewTestRepo, HeadSHA: "head"},
		comments: []scm.ReviewComment{{ID: "1", Author: "reviewer", Body: "fix the error handling", Created: time.Now()}},
		pipeline: &scm.Pipeline{ID: "CI-1", Status: scm.PipelineFailed},
	}
	cfg := config.ReviewResponseConfig{ReplyToComments: true, MaxFollowUpJobs: 1, FixFailedPipelines: true}
	poller := reviewpoller.New(cfg, reviewpoller.NewRuleBasedClassifier(nil), testLogger()).WithSCMBackend(backend)
	r := NewReconciler(testConfig(), testLogger(), WithTaskRunStore(store), WithEngine(&mockEngine{name: "claude-code"}),
		WithJobBuilder(jobbuilder.NewJobBuilder("test-ns")), WithReviewPoller(poller), WithSCMBackend(backend))
	defer r.stopEarly()
	r.restoreReviewTracking(ctx)

	store.listErr = errors.New("store temporarily unavailable")
	poller.PollOnce(ctx)
	assert.Empty(t, poller.DrainFollowUps())
	assert.Empty(t, backend.replies)

	store.listErr = nil
	poller.PollOnce(ctx)
	requests := poller.DrainFollowUps()
	require.Len(t, requests, 1)
	require.Len(t, requests[0].Comments, 1)
	assert.Equal(t, "1", requests[0].Comments[0].ID)
	require.NotNil(t, requests[0].FailedPipeline)
	assert.Equal(t, "CI-1", requests[0].FailedPipeline.ID)
	assert.Empty(t, backend.replies, "acknowledgement is deferred until launch")
}

type reviewReadStore struct {
	*taskrun.MemoryStore
	listErr error
}

func (s *reviewReadStore) List(ctx context.Context) ([]*taskrun.TaskRun, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.MemoryStore.List(ctx)
}
