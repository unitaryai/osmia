package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	typedbatch "k8s.io/client-go/kubernetes/typed/batch/v1"
	typedcore "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	restfake "k8s.io/client-go/rest/fake"
	ktesting "k8s.io/client-go/testing"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
	"github.com/unitaryai/osmia/pkg/plugin/scm"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

const (
	releaseNamespace = "test-ns"
	releaseRepo      = "https://gitlab.com/team/repo"
	releaseRequest   = releaseRepo + "/-/merge_requests/42"
	releaseSHA       = "a14346388d1f43b47e841054f8ca31e99d6e7048"
	releaseTestKey   = "gitlab/https://scm.example/api/v4/12/!42@" + releaseSHA
)

var (
	releaseAttemptStart  = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	releaseAttemptFinish = releaseAttemptStart.Add(time.Minute)
)

type releaseFixture struct {
	t                    *testing.T
	ctx                  context.Context
	cfg                  *config.Config
	db                   string
	scm                  *mergeReleaseSCM
	kube                 releaseTestKube
	originLog, resultLog string
	originLogs           sync.Map
	originFinishedAt     time.Time
	clock                *clocktesting.FakeClock
	commentError         error
	posts                atomic.Int32
	logger               *slog.Logger
}

func newReleaseFixture(t *testing.T) *releaseFixture {
	t.Helper()
	f := &releaseFixture{
		t: t, ctx: context.Background(), cfg: testConfig(), db: filepath.Join(t.TempDir(), "taskruns.db"),
		scm:       &mergeReleaseSCM{status: openReleaseRequest(), baseURL: "https://SCM.EXAMPLE:443/api/v4/"},
		originLog: releaseOriginLog("osmia/T-1", releaseRequest), originFinishedAt: releaseAttemptFinish,
		clock: clocktesting.NewFakeClock(time.Now()), logger: testLogger(),
	}
	f.cfg.Engines.Default = command.Name
	f.cfg.Engines.Command = &command.Config{
		Image: "tool:v1", Command: []string{"tool", "check"},
		Env:                 map[string]string{"TOOL_MODE": "configured"},
		SecretKeyRefs:       map[string]engine.SecretKeyRef{"TOOL_TOKEN": {SecretName: "tool-auth", Key: "token"}},
		ServiceAccountToken: true,
	}
	f.cfg.MergeRelease = config.MergeReleaseConfig{
		Enabled: true, Command: []string{"tool", "release"}, AllowedAuthors: []string{"publisher-bot"}, TargetBranch: "main",
	}
	logClient := restfake.CreateHTTPClient(func(req *http.Request) (*http.Response, error) {
		log := f.originLog
		if strings.Contains(req.URL.Path, "/release-pod/") {
			log = f.resultLog
		} else if stored, ok := f.originLogs.Load(path.Base(path.Dir(req.URL.Path))); ok {
			log = stored.(string)
		}
		return commandAPIResponse(http.StatusOK, "text/plain", log+"\n"), nil
	})
	fakeKube := fake.NewSimpleClientset()
	var jobUID atomic.Int32
	fakeKube.PrependReactor("create", "jobs", func(action ktesting.Action) (bool, runtime.Object, error) {
		job := action.(ktesting.CreateAction).GetObject().(*batchv1.Job)
		job.UID = types.UID("job-" + strconv.Itoa(int(jobUID.Add(1))))
		return false, nil, nil
	})
	f.kube = releaseTestKube{Interface: fakeKube, logs: kubernetes.NewForConfigOrDie(
		&rest.Config{Host: "https://kubernetes.example", Transport: logClient.Transport},
	).CoreV1()}
	return f
}

func (f *releaseFixture) openStore() *taskrun.SQLiteStore {
	f.t.Helper()
	store, err := taskrun.NewSQLiteStore(f.ctx, f.db, testLogger())
	require.NoError(f.t, err)
	f.t.Cleanup(func() { _ = store.Close() })
	return store
}

func (f *releaseFixture) start(store taskrun.TaskRunStore, options ...ReconcilerOption) (*Reconciler, *reviewpoller.Poller, *mockTicketing, func()) {
	f.t.Helper()
	logger := f.logger
	poller := reviewpoller.New(f.cfg.ReviewResponse, nil, logger).WithSCMBackend(f.scm)
	tb := newMockTicketing(nil)
	tickets := &releaseTestTicketing{mockTicketing: tb, ready: make(chan struct{}), posts: &f.posts, commentError: f.commentError}
	defaults := []ReconcilerOption{
		WithReviewPoller(poller), WithSCMBackend(f.scm), WithEngine(command.New(*f.cfg.Engines.Command)),
		WithTaskRunStore(store), WithTicketing(tickets), WithK8sClient(f.kube), WithNamespace(releaseNamespace),
		WithJobBuilder(jobbuilder.NewJobBuilder(releaseNamespace)),
	}
	r := NewReconciler(f.cfg, logger, append(defaults, options...)...)
	r.mergeReleaseClock = f.clock
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = r.Run(ctx, 10*time.Millisecond)
	}()
	stop := func() { cancel(); <-done }
	f.t.Cleanup(stop)
	select {
	case <-tickets.ready:
	case <-time.After(5 * time.Second):
		f.t.Fatal("reconciliation did not start")
	}
	return r, poller, tb, stop
}

func (f *releaseFixture) watchOrigin(r *Reconciler, poller *reviewpoller.Poller) string {
	f.t.Helper()
	id := f.finishOriginJob(r, false)
	require.Eventually(f.t, func() bool { return poller.IsTracked(releaseRequest) }, 5*time.Second, 5*time.Millisecond)
	return id
}

func (f *releaseFixture) finishOriginJob(r *Reconciler, prior bool) string {
	f.t.Helper()
	require.NoError(f.t, r.ProcessTicket(f.ctx, ticketing.Ticket{ID: "T-1", RepoURL: releaseRepo}))
	r.mu.Lock()
	run := r.taskRuns["T-1-1"]
	if prior {
		run.PriorMergeRequestURL, run.PriorBranchName = releaseRequest, "osmia/T-1"
	}
	id, jobName := run.ID, run.JobName
	r.mu.Unlock()
	job, err := f.jobs().Get(f.ctx, jobName, metav1.GetOptions{})
	require.NoError(f.t, err)
	completeReleaseTestJob(f.t, f.kube, *job, "pod-"+id, f.originFinishedAt)
	return id
}

func (f *releaseFixture) waitForRun(store taskrun.TaskRunStore, id string, state taskrun.State) *taskrun.TaskRun {
	f.t.Helper()
	var run *taskrun.TaskRun
	require.Eventually(f.t, func() bool {
		var err error
		run, err = store.Get(f.ctx, id)
		return err == nil && run.State == state
	}, 5*time.Second, 5*time.Millisecond, "task run %s did not reach %s", id, state)
	return run
}

func (f *releaseFixture) waitForComment(store taskrun.TaskRunStore, id string, attempts int, pending bool) *taskrun.TaskRun {
	f.t.Helper()
	var run *taskrun.TaskRun
	require.Eventually(f.t, func() bool {
		var err error
		run, err = store.Get(f.ctx, id)
		return err == nil && run.CommentAttempts == attempts && (run.CommentPending != "") == pending
	}, 5*time.Second, 5*time.Millisecond)
	return run
}

func (f *releaseFixture) jobs() typedbatch.JobInterface {
	return f.kube.BatchV1().Jobs(releaseNamespace)
}

func (f *releaseFixture) listJobs() []batchv1.Job {
	f.t.Helper()
	jobs, err := f.jobs().List(f.ctx, metav1.ListOptions{})
	require.NoError(f.t, err)
	return jobs.Items
}

func (f *releaseFixture) releaseJob() batchv1.Job {
	f.t.Helper()
	jobs := f.listJobs()
	require.Len(f.t, jobs, 2)
	for _, job := range jobs {
		if strings.HasPrefix(job.Name, "osmia-release-") {
			return job
		}
	}
	f.t.Fatal("release Job was not created")
	return batchv1.Job{}
}

func (f *releaseFixture) releaseCreateCount() int {
	count := 0
	for _, action := range f.kube.Interface.(*fake.Clientset).Actions() {
		if action.Matches("create", "jobs") {
			job := action.(ktesting.CreateAction).GetObject().(*batchv1.Job)
			if strings.HasPrefix(job.Name, "osmia-release-") {
				count++
			}
		}
	}
	return count
}

func (f *releaseFixture) assertReleasePod(job batchv1.Job) {
	f.t.Helper()
	spec := job.Spec.Template.Spec
	require.NotNil(f.t, spec.AutomountServiceAccountToken)
	assert.False(f.t, *spec.AutomountServiceAccountToken)
	require.Len(f.t, spec.Containers, 1)
	assert.Zero(f.t, len(spec.InitContainers))
	agent := spec.Containers[0]
	assert.Empty(f.t, agent.VolumeMounts)
	assert.Equal(f.t, f.cfg.Engines.Command.Image, agent.Image)
	assert.Equal(f.t, f.cfg.MergeRelease.Command, agent.Command)
	assert.EqualValues(f.t, 0, *job.Spec.BackoffLimit)
	assert.Zero(f.t, len(agent.EnvFrom))
	want := map[string]corev1.EnvVar{
		command.MergeRequestURLEnv: {Name: command.MergeRequestURLEnv, Value: releaseRequest},
		command.MergeSHAEnv:        {Name: command.MergeSHAEnv, Value: releaseSHA},
		"OSMIA_TASK_ID":            {Name: "OSMIA_TASK_ID", Value: "T-1"},
		"OSMIA_TASK_RUN_ID":        {Name: "OSMIA_TASK_RUN_ID", Value: job.Labels[jobbuilder.LabelTaskRunID]},
		"OSMIA_TICKET_ID":          {Name: "OSMIA_TICKET_ID", Value: "T-1"},
		"OSMIA_REPO_URL":           {Name: "OSMIA_REPO_URL", Value: releaseRepo},
		"TOOL_MODE":                {Name: "TOOL_MODE", Value: "configured"},
		"TOOL_TOKEN": {Name: "TOOL_TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "tool-auth"}, Key: "token",
		}}},
	}
	require.Equal(f.t, len(want), len(agent.Env))
	for _, variable := range agent.Env {
		assert.True(f.t, reflect.DeepEqual(want[variable.Name], variable), "unexpected environment configuration for %s", variable.Name)
		delete(want, variable.Name)
	}
}

func (f *releaseFixture) assertTicketComment(tb *mockTicketing, summary string) {
	f.t.Helper()
	if summary == "" {
		assert.Empty(f.t, tb.comments)
		return
	}
	comments := tb.comments["T-1"]
	require.Len(f.t, comments, 1)
	assert.Contains(f.t, comments[0], releaseTestKey)
	assert.Contains(f.t, comments[0], summary)
}

func (f *releaseFixture) assertRestoredWatch(want bool) {
	f.t.Helper()
	_, poller, _, stop := f.start(f.openStore())
	before := f.scm.lookups.Load()
	poller.Poll(f.ctx)
	stop()
	assert.Equal(f.t, want, poller.IsTracked(releaseRequest))
	if !want {
		assert.Equal(f.t, before, f.scm.lookups.Load())
	}
}

func releaseOriginLog(branch, request string) string {
	return fmt.Sprintf(`{"type":"result","success":true,"summary":"checked","branch_name":%q,"merge_request_url":%q}`, branch, request)
}

type releaseTestTicketing struct {
	*mockTicketing
	once         sync.Once
	ready        chan struct{}
	posts        *atomic.Int32
	commentError error
}

func (t *releaseTestTicketing) AddComment(ctx context.Context, id, comment string) error {
	t.posts.Add(1)
	if t.commentError != nil {
		return t.commentError
	}
	return t.mockTicketing.AddComment(ctx, id, comment)
}

func (t *releaseTestTicketing) PollReadyTickets(ctx context.Context) ([]ticketing.Ticket, error) {
	t.once.Do(func() { close(t.ready) })
	return t.mockTicketing.PollReadyTickets(ctx)
}

type mergeReleaseSCM struct {
	scm.Backend
	mu              sync.Mutex
	status          scm.PullRequest
	requests        map[string]scm.PullRequest
	comments        map[string][]string
	otherNotes      []scm.ReviewComment
	beforeListNotes func(context.Context)
	beforePostNote  func(context.Context)
	noteError       error
	acceptNote      bool
	err             error
	baseURL         string
	echoURL         bool
	lookups         atomic.Int32
}

func (*mergeReleaseSCM) Name() string { return "gitlab" }

func (s *mergeReleaseSCM) BaseURL() string { return s.baseURL }

func (*mergeReleaseSCM) AuthenticatedUser(context.Context) (string, error) { return "osmia-scm", nil }

func (s *mergeReleaseSCM) set(status scm.PullRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = status
	s.err = nil
}

func (s *mergeReleaseSCM) merge() {
	status := openReleaseRequest()
	status.State, status.MergeSHA = "merged", releaseSHA
	status.MergedAt = releaseAttemptFinish
	s.set(status)
}

func (s *mergeReleaseSCM) setRequest(request scm.PullRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.requests == nil {
		s.requests = make(map[string]scm.PullRequest)
	}
	s.requests[request.URL] = request
}

func (s *mergeReleaseSCM) ReplyToComment(ctx context.Context, requestURL, _, _, body string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.beforePostNote != nil {
		s.beforePostNote(ctx)
	}
	if s.noteError != nil && !s.acceptNote {
		return s.noteError
	}
	if s.comments == nil {
		s.comments = make(map[string][]string)
	}
	s.comments[requestURL] = append(s.comments[requestURL], body)
	return s.noteError
}

func (s *mergeReleaseSCM) ListReviewComments(ctx context.Context, requestURL string) ([]scm.ReviewComment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.beforeListNotes != nil {
		s.beforeListNotes(ctx)
	}
	if s.noteError != nil && !s.acceptNote {
		return nil, s.noteError
	}
	notes := append([]scm.ReviewComment(nil), s.otherNotes...)
	for _, body := range s.comments[requestURL] {
		notes = append(notes, scm.ReviewComment{Author: "osmia-scm", Body: body})
	}
	return notes, nil
}

func (s *mergeReleaseSCM) GetPullRequestStatus(_ context.Context, requestURL string) (*scm.PullRequest, error) {
	s.lookups.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	if request, ok := s.requests[requestURL]; ok {
		return &request, nil
	}
	status := s.status
	if s.echoURL {
		status.URL = requestURL
	}
	return &status, nil
}

func openReleaseRequest() scm.PullRequest {
	return scm.PullRequest{
		URL: releaseRequest, State: "open", Number: 42, ProjectID: 12, SourceProjectID: 12,
		BranchName: "osmia/T-1", BaseBranch: "main",
		Author: "publisher-bot", CreatedAt: releaseAttemptStart,
	}
}

type interruptedMergeReleaseStore struct {
	taskrun.TaskRunStore
	blockOrigin      atomic.Bool
	blockWatchClose  atomic.Bool
	blockLaunchWrite atomic.Bool
	originFailed     chan struct{}
	interruptLaunch  bool
	interruptComment bool
	interruptAck     atomic.Bool
	ackFailed        atomic.Bool
}

func (s *interruptedMergeReleaseStore) SaveIfState(ctx context.Context, run *taskrun.TaskRun, expected taskrun.State) (bool, error) {
	if run.VerifiedMergeRequest != nil && s.blockOrigin.Load() {
		select {
		case s.originFailed <- struct{}{}:
		default:
		}
		return false, errors.New("interrupted verified origin write")
	}
	return s.TaskRunStore.SaveIfState(ctx, run, expected)
}

func (s *interruptedMergeReleaseStore) UpdateIfState(ctx context.Context, id string, state taskrun.State, update func(*taskrun.TaskRun) (bool, error)) (*taskrun.TaskRun, error) {
	if state == taskrun.StateLaunching && s.blockLaunchWrite.Load() {
		return nil, errors.New("launch update could not start")
	}
	return s.TaskRunStore.UpdateIfState(ctx, id, state, func(run *taskrun.TaskRun) (bool, error) {
		watch := run.MergeReleaseWatch
		if s.interruptComment && run.CommentPending != "" {
			return false, errors.New("interrupted terminal comment delivery")
		}
		hadComment := run.CommentPending != ""
		changed, err := update(run)
		if watch == taskrun.MergeReleasePending && run.MergeReleaseWatch == taskrun.MergeReleaseClosed && s.blockWatchClose.Load() {
			return false, errors.New("interrupted watch close")
		}
		if hadComment && changed && run.CommentPending == "" && s.interruptAck.CompareAndSwap(true, false) {
			s.ackFailed.Store(true)
			return false, errors.New("interrupted comment acknowledgement")
		}
		if s.interruptLaunch && state == taskrun.StateLaunching && run.State == taskrun.StateRunning {
			return false, errors.New("interrupted after job creation")
		}
		return changed, err
	})
}

type releaseTestKube struct {
	kubernetes.Interface
	logs typedcore.CoreV1Interface
}

func (k releaseTestKube) CoreV1() typedcore.CoreV1Interface {
	return releaseTestCore{k.Interface.CoreV1(), k.logs}
}

type releaseTestCore struct {
	typedcore.CoreV1Interface
	logs typedcore.CoreV1Interface
}

func (c releaseTestCore) Pods(namespace string) typedcore.PodInterface {
	return releaseTestPods{c.CoreV1Interface.Pods(namespace), c.logs.Pods(namespace)}
}

type releaseTestPods struct {
	typedcore.PodInterface
	logs typedcore.PodInterface
}

func (p releaseTestPods) GetLogs(name string, opts *corev1.PodLogOptions) *rest.Request {
	return p.logs.GetLogs(name, opts)
}

func completeReleaseTestJob(t *testing.T, kube releaseTestKube, job batchv1.Job, podName string, finishedAt time.Time) {
	t.Helper()
	ctx := context.Background()
	require.NotEmpty(t, job.UID)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: podName, UID: types.UID(podName + "-uid"),
			Labels:          map[string]string{batchv1.ControllerUidLabel: string(job.UID), batchv1.JobNameLabel: job.Name},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(&job, batchv1.SchemeGroupVersion.WithKind("Job"))},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodSucceeded,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "agent", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					StartedAt: metav1.NewTime(releaseAttemptStart), FinishedAt: metav1.NewTime(finishedAt),
				}},
			}},
		},
	}
	_, err := kube.CoreV1().Pods(job.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = kube.BatchV1().Jobs(job.Namespace).Patch(ctx, job.Name, types.MergePatchType,
		[]byte(`{"status":{"conditions":[{"type":"Complete","status":"True"}]}}`), metav1.PatchOptions{}, "status")
	require.NoError(t, err)
}
