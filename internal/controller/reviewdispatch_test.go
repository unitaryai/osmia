package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/plugin/scm"
)

func TestReconcilerReviewRevisionBudget(t *testing.T) {
	for _, tc := range []struct {
		name     string
		override map[string]int
		limit    int
	}{
		{name: "defaults to three", limit: 3},
		{name: "uses the originating engine override", override: map[string]int{"claude-code": 2, "codex": 1}, limit: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.ReviewResponseConfig{MaxFollowUpJobsByEngine: tc.override}
			fixture := newReviewFixture(t, cfg)
			for i := 1; i <= tc.limit+2; i++ {
				fixture.feedback(fmt.Sprintf("fix issue %d", i))
				fixture.pollAndReconcile()
				jobs := fixture.jobs()
				require.Len(t, jobs, min(i, tc.limit))
				if i <= tc.limit {
					for _, job := range jobs {
						if len(job.Status.Conditions) == 0 {
							fixture.complete(job)
						}
					}
				}
				if i < tc.limit {
					assert.Empty(t, fixture.scm.notes)
				}
				if i == tc.limit {
					fixture.restart(cfg)
				}
			}
			assert.Equal(t, []string{reviewBudgetNotice}, fixture.scm.notes)
			assert.Equal(t, 1, countBudgetNotices(fixture.ticketing.comments["T-1"]))
		})
	}
}

func TestReconcilerSerialisesRevisionsAndKeepsFeedback(t *testing.T) {
	cfg := config.ReviewResponseConfig{}
	fixture := newReviewFixture(t, cfg)
	fixture.feedback("fix the first issue")
	fixture.pollAndReconcile()
	jobs := fixture.jobs()
	require.Len(t, jobs, 1)

	fixture.feedback("fix the second issue")
	fixture.pollAndReconcile()
	fixture.feedback("fix the third issue")
	fixture.restart(cfg)
	fixture.pollAndReconcile()
	require.Len(t, fixture.jobs(), 1)

	fixture.complete(jobs[0])
	fixture.pollAndReconcile()
	jobs = fixture.jobs()
	require.Len(t, jobs, 2)
	assert.Contains(t, fixture.engine.lastTask.Description, "fix the second issue")
	assert.Contains(t, fixture.engine.lastTask.Description, "fix the third issue")
	assert.NotContains(t, fixture.engine.lastTask.Description, "fix the first issue")
}

func TestReconcilerRecoversRevisionAfterLostCreateResponse(t *testing.T) {
	fixture := newReviewFixture(t, config.ReviewResponseConfig{})
	first := true
	fixture.client.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if !first {
			return false, nil, nil
		}
		first = false
		create := action.(k8stesting.CreateAction)
		job := create.GetObject().(*batchv1.Job)
		err := fixture.client.Tracker().Create(create.GetResource(), job.DeepCopy(), create.GetNamespace())
		require.NoError(t, err)
		return true, nil, errors.New("create response lost")
	})

	fixture.feedback("fix the first issue")
	fixture.pollAndReconcile()
	jobs := fixture.jobs()
	require.Len(t, jobs, 1)
	fixture.feedback("fix the next issue")
	fixture.pollAndReconcile()
	require.Len(t, fixture.jobs(), 1)

	fixture.complete(jobs[0])
	fixture.pollAndReconcile()
	require.Len(t, fixture.jobs(), 2)
	assert.Contains(t, fixture.engine.lastTask.Description, "fix the next issue")
	assert.NotContains(t, fixture.engine.lastTask.Description, "fix the first issue")
}

func TestReconcilerRechecksMergeRequestBeforeRevision(t *testing.T) {
	for _, tc := range []struct {
		name, state, branch, sourceRepo string
	}{
		{name: "closed", state: "closed", branch: "bot/branch", sourceRepo: reviewTestRepo},
		{name: "merged", state: "merged", branch: "bot/branch", sourceRepo: reviewTestRepo},
		{name: "branch changed", state: "open", branch: "other", sourceRepo: reviewTestRepo},
		{name: "source project changed", state: "open", branch: "bot/branch", sourceRepo: "https://gitlab.com/other/repo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newReviewFixture(t, config.ReviewResponseConfig{ReplyToComments: true})
			fixture.feedback("fix the issue")
			fixture.poller.PollOnce(fixture.ctx)
			fixture.scm.status.State = tc.state
			fixture.scm.status.BranchName = tc.branch
			fixture.scm.status.SourceRepoURL = tc.sourceRepo
			require.NoError(t, fixture.reconciler.reconcileOnce(fixture.ctx))
			assert.Empty(t, fixture.jobs())
			assert.Empty(t, fixture.scm.replies)
			runs, err := fixture.store.List(fixture.ctx)
			require.NoError(t, err)
			assert.Len(t, runs, 1)
		})
	}
}

func TestReconcilerLeavesRunningRevisionWhenMergeRequestCloses(t *testing.T) {
	fixture := newReviewFixture(t, config.ReviewResponseConfig{})
	fixture.feedback("fix the first issue")
	fixture.pollAndReconcile()
	jobs := fixture.jobs()
	require.Len(t, jobs, 1)

	fixture.feedback("fix the second issue")
	fixture.poller.PollOnce(fixture.ctx)
	fixture.scm.status.State = "closed"
	require.NoError(t, fixture.reconciler.reconcileOnce(fixture.ctx))
	require.Len(t, fixture.jobs(), 1)
	assert.Equal(t, jobs[0].Name, fixture.jobs()[0].Name)
}

func TestReconcilerFailedCIDoesNotSpendRevision(t *testing.T) {
	fixture := newReviewFixture(t, config.ReviewResponseConfig{FixFailedPipelines: true, MaxFollowUpJobs: 1})
	fixture.scm.pipeline = &scm.Pipeline{ID: "pipeline-1", Status: scm.PipelineFailed}
	fixture.pollAndReconcile()
	jobs := fixture.jobs()
	require.Len(t, jobs, 1)
	assert.Empty(t, fixture.scm.notes)
	fixture.complete(jobs[0])

	fixture.feedback("fix this review issue")
	fixture.pollAndReconcile()
	require.Len(t, fixture.jobs(), 2)
	assert.Equal(t, []string{reviewBudgetNotice}, fixture.scm.notes)
}

type reviewFixture struct {
	t          *testing.T
	ctx        context.Context
	store      *taskrun.MemoryStore
	scm        *commandReviewSCM
	client     *fake.Clientset
	ticketing  *mockTicketing
	engine     *recordingEngine
	reconciler *Reconciler
	poller     *reviewpoller.Poller
}

func newReviewFixture(t *testing.T, cfg config.ReviewResponseConfig) *reviewFixture {
	t.Helper()
	ctx := context.Background()
	store := taskrun.NewMemoryStore()
	origin := succeeded("origin", reviewTestMR, time.Now().Add(-time.Minute))
	origin.RepoURL, origin.Result.BranchName = reviewTestRepo, "bot/branch"
	origin.Engine, origin.CurrentEngine = "codex", "codex"
	require.NoError(t, store.Save(ctx, origin))
	f := &reviewFixture{
		t: t, ctx: ctx, store: store, client: fake.NewSimpleClientset(), ticketing: newMockTicketing(nil),
		scm: &commandReviewSCM{status: scm.PullRequest{State: "open", BranchName: "bot/branch", SourceRepoURL: reviewTestRepo}},
	}
	f.restart(cfg)
	return f
}

func (f *reviewFixture) restart(cfg config.ReviewResponseConfig) {
	f.t.Helper()
	if f.reconciler != nil {
		f.reconciler.stopEarly()
	}
	f.engine = &recordingEngine{name: "codex"}
	f.poller = reviewpoller.New(cfg, reviewpoller.NewRuleBasedClassifier(nil), testLogger()).WithSCMBackend(f.scm)
	controllerCfg := testConfig()
	controllerCfg.ReviewResponse = cfg
	r := NewReconciler(controllerCfg, testLogger(), WithTaskRunStore(f.store), WithTicketing(f.ticketing),
		WithSCMBackend(f.scm), WithReviewPoller(f.poller), WithEngine(f.engine),
		WithJobBuilder(jobbuilder.NewJobBuilder("test-ns")), WithK8sClient(f.client), WithNamespace("test-ns"))
	f.t.Cleanup(r.stopEarly)
	f.reconciler = r
	require.True(f.t, r.restoreRunningJobs(f.ctx))
	r.restoreReviewTracking(f.ctx)
}

func (f *reviewFixture) feedback(body string) {
	f.scm.comments = append(f.scm.comments, scm.ReviewComment{
		ID: fmt.Sprintf("comment-%d", len(f.scm.comments)+1), Author: "reviewer", Body: body, Created: time.Now(),
	})
}

func (f *reviewFixture) pollAndReconcile() {
	f.t.Helper()
	f.poller.PollOnce(f.ctx)
	require.NoError(f.t, f.reconciler.reconcileOnce(f.ctx))
}

func (f *reviewFixture) jobs() []batchv1.Job {
	f.t.Helper()
	jobs, err := f.client.BatchV1().Jobs("test-ns").List(f.ctx, metav1.ListOptions{})
	require.NoError(f.t, err)
	return jobs.Items
}

func (f *reviewFixture) complete(job batchv1.Job) {
	f.t.Helper()
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	_, err := f.client.BatchV1().Jobs("test-ns").UpdateStatus(f.ctx, &job, metav1.UpdateOptions{})
	require.NoError(f.t, err)
	require.NoError(f.t, f.reconciler.reconcileOnce(f.ctx))
}

func countBudgetNotices(comments []string) int {
	count := 0
	for _, comment := range comments {
		if comment == reviewBudgetNotice+"\n\n"+reviewTestMR {
			count++
		}
	}
	return count
}
