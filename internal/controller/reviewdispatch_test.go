package controller

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/plugin/scm"
)

func TestReconcilerReviewRevisionBudget(t *testing.T) {
	const limit = 3
	cfg := config.ReviewResponseConfig{}
	f := newReviewFixture(t, cfg)
	for i := 1; i <= limit+2; i++ {
		f.feedback(fmt.Sprintf("fix issue %d", i))
		f.pollAndReconcile()
		jobs := f.jobs()
		require.Len(t, jobs, min(i, limit))
		for _, job := range jobs {
			if len(job.Status.Conditions) == 0 {
				f.complete(job)
			}
		}
		if i == limit {
			f.restart(cfg)
		}
	}
	assert.Len(t, f.scm.notes, 1)
	assert.Equal(t, 1, countBudgetNotices(f.ticketing.comments["T-1"]))
}

func TestReconcilerClaimsLastRevisionAcrossSQLiteConnections(t *testing.T) {
	cfg := config.ReviewResponseConfig{MaxFollowUpJobs: 1}
	first := newReviewFixture(t, cfg)
	path := filepath.Join(t.TempDir(), "revisions.db")
	a, err := taskrun.NewSQLiteStore(first.ctx, path, testLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = a.Close() })
	b, err := taskrun.NewSQLiteStore(first.ctx, path, testLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close() })
	origin, err := first.store.Get(first.ctx, "origin")
	require.NoError(t, err)
	require.NoError(t, a.Save(first.ctx, origin))
	first.store = a
	first.restart(cfg)
	second := newReviewFixture(t, cfg)
	second.store, second.client = b, first.client
	second.restart(cfg)
	first.feedback("fix the first issue")
	second.feedback("fix the second issue")
	second.scm.comments[0].ID = "other-comment"
	first.poller.PollOnce(first.ctx)
	second.poller.PollOnce(second.ctx)
	firstRequest := first.poller.DrainFollowUps()[0]
	secondRequest := second.poller.DrainFollowUps()[0]

	preparing, resume := make(chan struct{}), make(chan struct{})
	first.reconciler.sessionStore = reviewPreparation{prepare: func() {
		close(preparing)
		<-resume
	}}
	done := make(chan bool, 1)
	go func() { done <- first.reconciler.processFollowUpTask(first.ctx, firstRequest) }()
	select {
	case <-preparing:
	case <-time.After(5 * time.Second):
		t.Fatal("first dispatch did not reach preparation")
	}
	launched := second.reconciler.processFollowUpTask(second.ctx, secondRequest)
	close(resume)
	require.True(t, <-done)
	require.False(t, launched)
	require.Len(t, first.jobs(), 1)
	first.complete(first.jobs()[0])
	second.pollAndReconcile()
	require.Len(t, first.jobs(), 1)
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

func TestReconcilerAdoptsJobOnAlreadyExists(t *testing.T) {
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
		return true, nil, apierrors.NewAlreadyExists(create.GetResource().GroupResource(), job.Name)
	})

	fixture.feedback("fix the first issue")
	fixture.pollAndReconcile()
	jobs := fixture.jobs()
	require.Len(t, jobs, 1)
	runs, err := fixture.store.List(fixture.ctx)
	require.NoError(t, err)
	for _, tr := range runs {
		if tr.ReviewPRURL != "" {
			assert.Equal(t, taskrun.StateRunning, tr.State)
			assert.Equal(t, jobs[0].Name, tr.JobName)
		}
	}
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

func TestReconcilerRetainsSlotForAnUnconfirmedJobThatDisappeared(t *testing.T) {
	cfg := config.ReviewResponseConfig{MaxFollowUpJobs: 1}
	f := newReviewFixture(t, cfg)
	f.client.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		create := action.(k8stesting.CreateAction)
		job := create.GetObject().(*batchv1.Job)
		require.NoError(t, f.client.Tracker().Create(create.GetResource(), job, create.GetNamespace()))
		require.NoError(t, f.client.Tracker().Delete(create.GetResource(), create.GetNamespace(), job.Name))
		return true, nil, errors.New("create response lost")
	})
	f.feedback("fix the first issue")
	f.pollAndReconcile()
	runs, err := f.store.List(f.ctx)
	require.NoError(t, err)
	for _, tr := range runs {
		if tr.ReviewPRURL != "" {
			expired := time.Now().Add(-time.Minute)
			tr.ReviewLaunchDeadline = &expired
			require.NoError(t, f.store.Save(f.ctx, tr))
		}
	}
	f.restart(cfg)
	f.feedback("fix the next issue")
	f.pollAndReconcile()
	creates := 0
	for _, action := range f.client.Actions() {
		if action.Matches("create", "jobs") {
			creates++
		}
	}
	assert.Equal(t, 1, creates)
	assert.Len(t, f.scm.notes, 1)
}

func TestReconcilerRecordsLaunchBeforeAcknowledging(t *testing.T) {
	cfg := config.ReviewResponseConfig{FixFailedPipelines: true, ReplyToComments: true}
	f := newReviewFixture(t, cfg)
	f.feedback("fix the first issue")
	f.scm.onReply = func() {
		f.scm.pipeline = &scm.Pipeline{ID: "new-failure", Status: scm.PipelineFailed, FailedAt: time.Now()}
		f.scm.onReply = nil
	}
	f.pollAndReconcile()
	require.Len(t, f.jobs(), 1)
	f.complete(f.jobs()[0])
	f.pollAndReconcile()
	require.Len(t, f.jobs(), 2)
}

type reviewPreparation struct {
	engine.SessionStore
	prepare func()
}

func (s reviewPreparation) Prepare(context.Context, string) error {
	s.prepare()
	return nil
}

func TestReconcilerRechecksReviewAfterPreparation(t *testing.T) {
	for _, closed := range []bool{true, false} {
		cfg := config.ReviewResponseConfig{MaxFollowUpJobs: 1}
		f := newReviewFixture(t, cfg)
		f.scm.status.HeadSHA = "first"
		f.feedback("fix the issue")
		f.reconciler.sessionStore = reviewPreparation{prepare: func() {
			if closed {
				f.scm.status.State = "closed"
			} else {
				f.scm.status.HeadSHA = "next"
			}
		}}
		f.pollAndReconcile()
		require.Len(t, f.jobs(), 0)
		if !closed {
			f.reconciler.sessionStore = nil
			f.pollAndReconcile()
			require.Len(t, f.jobs(), 1)
		}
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

func TestReconcilerFailedCISharesReviewBudget(t *testing.T) {
	fixture := newReviewFixture(t, config.ReviewResponseConfig{FixFailedPipelines: true, MaxFollowUpJobs: 2})
	fixture.scm.pipeline = &scm.Pipeline{ID: "pipeline-1", Status: scm.PipelineFailed}
	fixture.pollAndReconcile()
	jobs := fixture.jobs()
	require.Len(t, jobs, 1)
	fixture.complete(jobs[0])

	fixture.feedback("fix this review issue")
	fixture.pollAndReconcile()
	jobs = fixture.jobs()
	require.Len(t, jobs, 2)
	assert.Len(t, fixture.scm.notes, 1)
	for _, job := range jobs {
		if len(job.Status.Conditions) == 0 {
			fixture.complete(job)
		}
	}
	fixture.scm.pipeline = &scm.Pipeline{ID: "pipeline-2", Status: scm.PipelineFailed}
	fixture.pollAndReconcile()
	assert.Len(t, fixture.jobs(), 2)
}

func TestReconcilerResumesReviewsWhenBudgetIncreases(t *testing.T) {
	cfg := config.ReviewResponseConfig{MaxFollowUpJobs: 1}
	fixture := newReviewFixture(t, cfg)
	fixture.feedback("fix the first issue")
	fixture.pollAndReconcile()
	require.Len(t, fixture.jobs(), 1)
	fixture.complete(fixture.jobs()[0])

	cfg.MaxFollowUpJobs = 2
	fixture.restart(cfg)
	fixture.feedback("fix the second issue")
	fixture.pollAndReconcile()
	assert.Len(t, fixture.jobs(), 2)
}

func TestReconcilerRemembersDeclinedFeedbackAfterRestart(t *testing.T) {
	for _, name := range []string{"allowlist", "classification", "size", "provenance", "dispatch refusal"} {
		t.Run(name, func(t *testing.T) {
			cfg := config.ReviewResponseConfig{}
			fixture := newReviewFixture(t, cfg)
			path := filepath.Join(t.TempDir(), "reviews.db")
			store, err := taskrun.NewSQLiteStore(fixture.ctx, path, testLogger())
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			origin, err := fixture.store.Get(fixture.ctx, "origin")
			require.NoError(t, err)
			fixture.store = store
			fixture.feedback("fix this issue")
			switch name {
			case "allowlist":
				cfg.BotAuthors = []string{"bot"}
			case "classification":
				fixture.scm.comments[0].Body = "Looks good to me"
			case "size":
				fixture.scm.comments[0].Body += strings.Repeat("x", 101*1024)
			case "provenance":
				fixture.scm.status.BranchName = "another-branch"
			}
			require.NoError(t, store.Save(fixture.ctx, origin))
			fixture.restart(cfg)
			if name == "dispatch refusal" {
				fixture.engine.specErr = errors.New("cannot build execution spec")
			}
			fixture.pollAndReconcile()
			require.Empty(t, fixture.jobs())

			require.NoError(t, store.Close())
			reopened, err := taskrun.NewSQLiteStore(fixture.ctx, path, testLogger())
			require.NoError(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			fixture.store = reopened
			fixture.scm.status.BranchName = origin.Result.BranchName
			fixture.scm.comments[0].Body = "fix the edited issue"
			cfg.BotAuthors = nil
			fixture.restart(cfg)
			fixture.feedback("fix new issue")
			fixture.pollAndReconcile()
			require.Len(t, fixture.jobs(), 1)
			assert.Contains(t, fixture.engine.lastTask.Description, "fix new issue")
			assert.NotContains(t, fixture.engine.lastTask.Description, "fix the edited issue")
		})
	}
}

type reviewFixture struct {
	t          *testing.T
	ctx        context.Context
	store      taskrun.TaskRunStore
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
	cfg.Enabled = true
	f.poller = reviewpoller.New(cfg, reviewpoller.NewRuleBasedClassifier(nil), testLogger()).WithSCMBackend(f.scm)
	controllerCfg := testConfig()
	controllerCfg.ReviewResponse = cfg
	r := NewReconciler(controllerCfg, testLogger(), WithTaskRunStore(f.store), WithTicketing(f.ticketing),
		WithSCMBackend(f.scm), WithReviewPoller(f.poller), WithEngine(f.engine),
		WithJobBuilder(jobbuilder.NewJobBuilder("test-ns")), WithK8sClient(f.client), WithNamespace("test-ns"))
	f.t.Cleanup(r.stopEarly)
	f.reconciler = r
	require.True(f.t, r.restoreRunningJobs(f.ctx))
	r.jobsRecovered.Store(true)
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
