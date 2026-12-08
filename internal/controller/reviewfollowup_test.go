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
			origin.Result.BranchName = "actual"
			require.NoError(t, store.Save(ctx, origin))
			backend := &commandReviewSCM{
				status:   scm.PullRequest{State: "open", BranchName: "actual", SourceRepoURL: reviewTestRepo, HeadSHA: "head"},
				comments: []scm.ReviewComment{{ID: "1", Author: "reviewer", Body: tt.body, Created: time.Now()}},
			}
			poller := reviewpoller.New(config.ReviewResponseConfig{ReplyToComments: true, MaxFollowUpJobs: 1}, reviewpoller.NewRuleBasedClassifier(nil), testLogger()).WithSCMBackend(backend)
			client := fake.NewSimpleClientset()
			cfg := testConfig()
			cfg.ReviewResponse.Enabled = true
			r := NewReconciler(cfg, testLogger(), WithTaskRunStore(store), WithEngine(tt.engine),
				WithJobBuilder(jobbuilder.NewJobBuilder("test-ns", jobbuilder.WithPodAnnotations(tt.annotations))),
				WithK8sClient(client), WithNamespace("test-ns"), WithTicketing(newMockTicketing(nil)), WithReviewPoller(poller), WithSCMBackend(backend))
			defer r.stopEarly()

			r.restoreReviewTracking(ctx)
			poller.PollOnce(ctx)
			assert.Empty(t, backend.replies)
			require.True(t, r.tick(ctx, false))
			jobs, err := client.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			assert.True(t, len(jobs.Items) == 0, "declined follow-ups must not create a job")
			runs, err := store.List(ctx)
			require.NoError(t, err)
			require.Len(t, runs, 1, "declining oversized input must not leave a pending task run")

			origin.TicketDescription = "Original task"
			require.NoError(t, store.Save(ctx, origin))
			backend.comments = append(backend.comments, scm.ReviewComment{
				ID: "2", Author: "reviewer", Body: "fix the second issue", Created: time.Now(),
			})
			poller.PollOnce(ctx)
			requests := poller.DrainFollowUps()
			require.Len(t, requests, 1, "declining oversized input must leave the slot for the next batch")
			require.Len(t, requests[0].Comments, 1)
			assert.Equal(t, "2", requests[0].Comments[0].ID)
			assert.Empty(t, backend.replies)

			if tt.annotations != nil {
				r.jobBuilder = jobbuilder.NewJobBuilder("test-ns")
			}
			r.processFollowUpTask(ctx, requests[0])
			jobs, err = client.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			require.Len(t, jobs.Items, 1)
		})
	}
}

func TestReviewFollowUpValidatesBeforeAcknowledging(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*taskrun.TaskRun, *scm.PullRequest, *taskrun.TaskRun)
		retry  bool
	}{
		{"missing branch", func(_ *taskrun.TaskRun, mr *scm.PullRequest, _ *taskrun.TaskRun) {
			mr.BranchName = ""
		}, true},
		{"missing source repo", func(_ *taskrun.TaskRun, mr *scm.PullRequest, _ *taskrun.TaskRun) {
			mr.SourceRepoURL = ""
		}, true},
		{"fork", func(_ *taskrun.TaskRun, mr *scm.PullRequest, _ *taskrun.TaskRun) {
			mr.SourceRepoURL = "https://gitlab.com/fork/repo"
		}, false},
		{"origin has no recorded branch", func(run *taskrun.TaskRun, _ *scm.PullRequest, _ *taskrun.TaskRun) {
			run.Result.BranchName = ""
		}, false},
		{"source branch differs from the recorded branch", func(run *taskrun.TaskRun, _ *scm.PullRequest, _ *taskrun.TaskRun) {
			run.Result.BranchName = "other"
		}, false},
		{"source differs from ticket repo", func(run *taskrun.TaskRun, _ *scm.PullRequest, _ *taskrun.TaskRun) {
			run.RepoURL = "https://gitlab.com/other/repo"
		}, false},
		{"ambiguous engine history", func(run *taskrun.TaskRun, _ *scm.PullRequest, _ *taskrun.TaskRun) {
			run.EngineAttempts = []string{"claude-code", command.Name}
			run.ResultEngine = command.Name
		}, false},
		{"legacy reporter disagrees with engine fields", func(run *taskrun.TaskRun, _ *scm.PullRequest, _ *taskrun.TaskRun) {
			run.ResultEngine = "claude-code"
		}, false},
		{"legacy attempt disagrees with configured engine", func(run *taskrun.TaskRun, _ *scm.PullRequest, _ *taskrun.TaskRun) {
			run.Engine = "claude-code"
			run.EngineAttempts = []string{command.Name}
		}, false},
		{"legacy attempt disagrees with current engine", func(run *taskrun.TaskRun, _ *scm.PullRequest, _ *taskrun.TaskRun) {
			run.CurrentEngine = "claude-code"
			run.EngineAttempts = []string{command.Name}
		}, false},
		{"reporter conflicts with recorded provenance", func(run *taskrun.TaskRun, _ *scm.PullRequest, _ *taskrun.TaskRun) {
			run.ResultEngine = command.Name
			run.MergeRequestEngines = map[string]string{reviewTestMR: "claude-code"}
		}, false},
		{"runs disagree on engine", func(_ *taskrun.TaskRun, _ *scm.PullRequest, later *taskrun.TaskRun) {
			later.Engine, later.CurrentEngine = "claude-code", "claude-code"
		}, false},
		{"runs disagree on ticket", func(_ *taskrun.TaskRun, _ *scm.PullRequest, later *taskrun.TaskRun) {
			later.TicketID = "other-ticket"
		}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			store := taskrun.NewMemoryStore()
			origin := succeeded("origin", reviewTestMR, time.Now().Add(-time.Minute))
			origin.Engine, origin.CurrentEngine, origin.RepoURL = command.Name, command.Name, reviewTestRepo
			origin.Result.BranchName = "actual"
			later := succeeded("later", reviewTestMR, time.Now())
			later.Engine, later.CurrentEngine, later.RepoURL = command.Name, command.Name, reviewTestRepo
			mr := scm.PullRequest{State: "open", BranchName: "actual", SourceRepoURL: reviewTestRepo}
			comment := scm.ReviewComment{ID: "1", Author: "reviewer", Body: "fix the error handling", Created: time.Now()}
			backend := &commandReviewSCM{status: mr, comments: []scm.ReviewComment{comment}}
			poller := reviewpoller.New(config.ReviewResponseConfig{ReplyToComments: true}, reviewpoller.NewRuleBasedClassifier(nil), testLogger()).WithSCMBackend(backend)
			cfg := testConfig()
			cfg.ReviewResponse.Enabled = true
			r := NewReconciler(cfg, testLogger(), WithTaskRunStore(store), WithEngine(commandEngine()),
				WithEngine(claudecode.New()), WithReviewPoller(poller), WithSCMBackend(backend))
			defer r.stopEarly()

			original, subsequent := *origin, *later
			originalResult := *origin.Result
			tt.change(origin, &backend.status, later)
			require.NoError(t, store.Save(ctx, origin))
			require.NoError(t, store.Save(ctx, later))
			r.restoreReviewTracking(ctx)
			poller.PollOnce(ctx)
			assert.Empty(t, poller.DrainFollowUps())
			assert.Empty(t, backend.replies)

			original.Result = &originalResult
			require.NoError(t, store.Save(ctx, &original))
			require.NoError(t, store.Save(ctx, &subsequent))
			backend.status = mr
			if !tt.retry {
				comment.ID = "2"
				backend.comments = append(backend.comments, comment)
			}
			poller.PollOnce(ctx)
			requests := poller.DrainFollowUps()
			require.Len(t, requests, 1)
			require.Len(t, requests[0].Comments, 1)
			assert.Equal(t, comment.ID, requests[0].Comments[0].ID)
		})
	}
}

func TestReviewFollowUpPollUsesVerifiedOriginMetadata(t *testing.T) {
	ctx := context.Background()
	store := taskrun.NewMemoryStore()
	origin := succeeded("first", reviewTestMR, time.Now().Add(-time.Minute))
	origin.RepoURL, origin.TicketTitle, origin.TicketDescription = reviewTestRepo, "First title", "First description"
	origin.Result.BranchName = "actual"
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
	cfg := testConfig()
	cfg.ReviewResponse.Enabled = true
	r := NewReconciler(cfg, testLogger(), WithTaskRunStore(store), WithEngine(eng),
		WithJobBuilder(jobbuilder.NewJobBuilder("test-ns")), WithK8sClient(client), WithNamespace("test-ns"), WithReviewPoller(poller), WithSCMBackend(backend))
	defer r.stopEarly()

	r.restoreReviewTracking(ctx)
	poller.PollOnce(ctx)
	requests := poller.DrainFollowUps()
	require.Len(t, requests, 1)
	req := requests[0]
	origin.TicketTitle = "Changed title"
	origin.ResultEngine = command.Name
	require.True(t, r.processFollowUpTask(ctx, req))
	assert.Equal(t, "First title [review follow-up]", eng.lastTask.Title)
	assert.Contains(t, eng.lastTask.Description, origin.TicketDescription)
	assert.NotContains(t, eng.lastTask.Description, later.TicketDescription)
}

func TestReviewFollowUpRetriesStoreReadFailure(t *testing.T) {
	ctx := context.Background()
	store := &reviewReadStore{MemoryStore: taskrun.NewMemoryStore()}
	origin := succeeded("origin", reviewTestMR, time.Now())
	origin.RepoURL = reviewTestRepo
	origin.Result.BranchName = "actual"
	origin.CurrentEngine = origin.Engine
	require.NoError(t, store.Save(ctx, origin))
	backend := &commandReviewSCM{
		status:   scm.PullRequest{State: "open", BranchName: "actual", SourceRepoURL: reviewTestRepo, HeadSHA: "head"},
		comments: []scm.ReviewComment{{ID: "1", Author: "reviewer", Body: "fix the error handling", Created: time.Now()}},
		pipeline: &scm.Pipeline{ID: "CI-1", Status: scm.PipelineFailed},
	}
	cfg := config.ReviewResponseConfig{Enabled: true, ReplyToComments: true, MaxFollowUpJobs: 1, FixFailedPipelines: true}
	poller := reviewpoller.New(cfg, reviewpoller.NewRuleBasedClassifier(nil), testLogger()).WithSCMBackend(backend)
	controllerCfg := testConfig()
	controllerCfg.ReviewResponse = cfg
	r := NewReconciler(controllerCfg, testLogger(), WithTaskRunStore(store), WithEngine(&mockEngine{name: "claude-code"}),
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
