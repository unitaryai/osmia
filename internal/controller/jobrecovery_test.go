package controller

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	batchclient "k8s.io/client-go/kubernetes/typed/batch/v1"
	k8stesting "k8s.io/client-go/testing"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/tournament"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

const recoveryNamespace = "osmia"

func runningRun(id, key, job string, updated time.Time) *taskrun.TaskRun {
	return &taskrun.TaskRun{
		ID:                id,
		IdempotencyKey:    key,
		TicketID:          "ticket-" + key,
		TicketTitle:       "Title of " + key,
		TicketDescription: "Description of " + key,
		RepoURL:           "https://github.com/acme/widgets",
		State:             taskrun.StateRunning,
		JobName:           job,
		CreatedAt:         updated.Add(-time.Minute),
		UpdatedAt:         updated,
	}
}

func agentJob(name string) *batchv1.Job {
	return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: recoveryNamespace}}
}

func TestRunningTaskRunsToRestore(t *testing.T) {
	now := time.Now()
	older := runningRun("tr-old", "k1", "job-old", now.Add(-time.Hour))
	newer := runningRun("tr-new", "k1", "job-new", now)
	succeeded := runningRun("tr-done", "k2", "job-done", now)
	succeeded.State = taskrun.StateSucceeded
	noJob := runningRun("tr-nojob", "k3", "", now)
	other := runningRun("tr-other", "k4", "job-other", now.Add(-2*time.Hour))
	finishedLater := runningRun("tr-finished", "k1", "job-finished", now)
	finishedLater.State = taskrun.StateSucceeded

	tests := []struct {
		name string
		runs []*taskrun.TaskRun
		want []string
	}{
		{name: "nothing persisted", runs: nil, want: []string{}},
		{name: "only running runs with a job are picked", runs: []*taskrun.TaskRun{succeeded, noJob, other}, want: []string{"tr-other"}},
		{name: "the newest run per key wins", runs: []*taskrun.TaskRun{newer, older}, want: []string{"tr-new"}},
		{name: "oldest first", runs: []*taskrun.TaskRun{newer, other}, want: []string{"tr-other", "tr-new"}},
		{name: "a newer finished run beats an older running one", runs: []*taskrun.TaskRun{older, finishedLater}, want: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := runningTaskRunsToRestore(tt.runs)
			ids := make([]string, 0, len(got))
			for _, tr := range got {
				ids = append(ids, tr.ID)
			}
			assert.Equal(t, tt.want, ids)
		})
	}
}

// TestRestoreRunningJobs_SurvivesRestart covers the motivating case: the
// controller is replaced while an agent Job runs, and the new process must
// track that Job again, count it against the concurrency limit, and have the
// ticket details completion handling needs.
func TestRestoreRunningJobs_SurvivesRestart(t *testing.T) {
	ctx := context.Background()
	store := taskrun.NewMemoryStore()
	live := runningRun("tr-live", "k-live", "job-live", time.Now())
	live.TicketURL = "https://example.org/tickets/k-live"
	require.NoError(t, store.Save(ctx, live))

	r := NewReconciler(&config.Config{}, testLogger(),
		WithTaskRunStore(store),
		WithK8sClient(fake.NewSimpleClientset(agentJob("job-live"))),
		WithNamespace(recoveryNamespace),
	)
	require.Zero(t, r.activeJobCount(), "a fresh process starts with nothing tracked")

	r.restoreRunningJobs(ctx)

	got, ok := r.GetTaskRun("k-live")
	require.True(t, ok)
	assert.Equal(t, "tr-live", got.ID)
	assert.Equal(t, 1, r.activeJobCount())
	assert.Equal(t, ticketing.Ticket{
		ID:          "ticket-k-live",
		Title:       "Title of k-live",
		Description: "Description of k-live",
		RepoURL:     "https://github.com/acme/widgets",
		ExternalURL: live.TicketURL,
	}, r.ticketCache["ticket-k-live"])
	assert.Equal(t, live.TicketURL, r.taskForRun(got).TicketURL)
}

func TestRunSettlesRetryingRunAfterRestart(t *testing.T) {
	for _, tt := range []struct {
		name       string
		pendingJob string
	}{
		{name: "replacement missing", pendingJob: "job-1-r1"},
		{name: "no replacement recorded"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := &snapshotStore{MemoryStore: taskrun.NewMemoryStore()}
			tr := runningRun("tr-1", "k1", "job-1", time.Now())
			tr.State = taskrun.StateRetrying
			tr.PendingJobName = tt.pendingJob
			tr.MaxRetries = 2

			job := agentJob(tr.JobName)
			if tt.pendingJob == "" {
				job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
				tr.RetryCount = tr.MaxRetries
			}
			require.NoError(t, store.Save(ctx, tr))
			backend := newMockTicketing(nil)
			r := NewReconciler(testConfig(), testLogger(),
				WithTaskRunStore(store),
				WithK8sClient(fake.NewSimpleClientset(job)),
				WithNamespace(recoveryNamespace),
				WithTicketing(backend),
			)
			runThroughRecovery(t, r)

			stored, err := store.Get(ctx, tr.ID)
			require.NoError(t, err)
			assert.Equal(t, taskrun.StateFailed, stored.State)
			assert.True(t, stored.IsTerminal())
			assert.Equal(t, []string{tr.TicketID}, backend.markedFailed)
		})
	}
}

func runThroughRecovery(t *testing.T, r *Reconciler) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r.ticketing = &stopAfterRecoveryPoll{Backend: r.ticketing, cancel: cancel}
	require.ErrorIs(t, r.Run(ctx, time.Millisecond), context.Canceled)
}

type stopAfterRecoveryPoll struct {
	ticketing.Backend
	cancel context.CancelFunc
	polled bool
}

func (b *stopAfterRecoveryPoll) PollReadyTickets(ctx context.Context) ([]ticketing.Ticket, error) {
	if b.polled {
		b.cancel()
	}
	b.polled = true
	return b.Backend.PollReadyTickets(ctx)
}

func TestAdoptRunningJobs(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name        string
		run         *taskrun.TaskRun
		jobs        []*batchv1.Job
		preTracked  bool
		wantTracked bool
		want        jobRecoveryCounts
	}{
		{
			name:        "a run whose job still exists is restored",
			run:         runningRun("tr-1", "k1", "job-1", now),
			jobs:        []*batchv1.Job{agentJob("job-1")},
			wantTracked: true,
			want:        jobRecoveryCounts{restored: 1},
		},
		{
			name: "a run whose job is gone is left alone",
			run:  runningRun("tr-1", "k1", "job-1", now),
			want: jobRecoveryCounts{jobGone: 1},
		},
		{
			name: "a tournament run is skipped",
			run: func() *taskrun.TaskRun {
				tr := runningRun("tr-1", "k1", "job-1", now)
				tr.TournamentID = "tournament-1"
				return tr
			}(),
			jobs: []*batchv1.Job{agentJob("job-1")},
			want: jobRecoveryCounts{tournament: 1},
		},
		{
			name:        "a key this process already tracks is not replaced",
			run:         runningRun("tr-1", "k1", "job-1", now),
			jobs:        []*batchv1.Job{agentJob("job-1")},
			preTracked:  true,
			wantTracked: true,
			want:        jobRecoveryCounts{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			for _, j := range tt.jobs {
				_, err := client.BatchV1().Jobs(recoveryNamespace).Create(context.Background(), j, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			r := NewReconciler(&config.Config{}, testLogger(),
				WithK8sClient(client),
				WithNamespace(recoveryNamespace),
			)
			current := &taskrun.TaskRun{ID: "tr-current", IdempotencyKey: "k1", State: taskrun.StateRunning}
			if tt.preTracked {
				r.taskRuns["k1"] = current
			}

			got := r.adoptRunningJobs(context.Background(), []*taskrun.TaskRun{tt.run})

			assert.Equal(t, tt.want, got)
			tracked, ok := r.GetTaskRun("k1")
			assert.Equal(t, tt.wantTracked, ok)
			if tt.preTracked {
				assert.Same(t, current, tracked, "the run this process started must be kept")
			}
		})
	}
}

// TestAdoptTaskRun_RestoresEngineChain checks that a re-adopted run can still
// fall back to the next engine if its Job fails.
func TestAdoptTaskRun_RestoresEngineChain(t *testing.T) {
	r := NewReconciler(&config.Config{}, testLogger())
	tr := runningRun("tr-1", "k1", "job-1", time.Now())
	tr.EngineChain = []string{"claude-code", "codex"}

	require.True(t, r.adoptTaskRun(tr))

	assert.Equal(t, []string{"claude-code", "codex"}, r.engineChains["k1"])
}

// TestRestoreRunningJobs_RetriesAfterLookupFailure checks that a passing API
// error does not leave a live Job unwatched until the next restart: recovery
// reports itself incomplete, and the next pass adopts the run.
func TestRestoreRunningJobs_RetriesAfterLookupFailure(t *testing.T) {
	ctx := context.Background()
	store := taskrun.NewMemoryStore()
	require.NoError(t, store.Save(ctx, runningRun("tr-1", "k1", "job-1", time.Now())))

	client := fake.NewSimpleClientset(agentJob("job-1"))
	failures := 1
	client.PrependReactor("get", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failures == 0 {
			return false, nil, nil
		}
		failures--
		return true, nil, errors.New("api server unavailable")
	})
	r := NewReconciler(&config.Config{}, testLogger(),
		WithTaskRunStore(store),
		WithK8sClient(client),
		WithNamespace(recoveryNamespace),
	)

	assert.False(t, r.restoreRunningJobs(ctx), "a failed lookup leaves recovery incomplete")
	_, tracked := r.GetTaskRun("k1")
	assert.False(t, tracked)

	assert.True(t, r.restoreRunningJobs(ctx))
	_, tracked = r.GetTaskRun("k1")
	assert.True(t, tracked)
}

// TestResolvePodName_UsesJobName checks the stream reader finds the pod of
// the run's current Job. Continuation, retry and fallback Jobs carry a
// suffixed TaskRun ID label, so a lookup by TaskRun ID found the first
// attempt's pod instead.
func TestResolvePodName_UsesJobName(t *testing.T) {
	pod := func(name, job string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: recoveryNamespace,
				Labels:    map[string]string{batchv1.JobNameLabel: job},
			},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "agent",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
			}}},
		}
	}
	client := fake.NewSimpleClientset(
		pod("first-attempt", "osmia-tr-1"),
		pod("fallback-attempt", "osmia-tr-1-fb2"),
	)
	r := NewReconciler(&config.Config{}, testLogger(), WithK8sClient(client), WithNamespace(recoveryNamespace))

	got, err := r.resolveAgentPod(context.Background(), "osmia-tr-1-fb2")

	require.NoError(t, err)
	assert.Equal(t, "fallback-attempt", got.Name)
}

// TestLaunchFallbackJob_PersistsNewJob checks the fallback launch is saved,
// so a restart finds the fallback Job rather than a Retrying run pointing at
// the previous engine's Job.
func TestLaunchFallbackJob_PersistsNewJob(t *testing.T) {
	tr := runningTaskRun()
	tr.JobName = "job-tr-1"
	r, _ := diagnosisReconciler(tr, []string{"claude-code", "codex"}, false)
	r.taskRunStore = &snapshotStore{MemoryStore: taskrun.NewMemoryStore()}
	r.jobBuilder = &mockJobBuilder{}
	r.k8sClient = fake.NewSimpleClientset()
	r.namespace = "test-ns"

	r.handleJobFailed(context.Background(), tr, "tests did not pass")

	stored, err := r.taskRunStore.Get(context.Background(), tr.ID)
	require.NoError(t, err)
	assert.Equal(t, taskrun.StateRunning, stored.State)
	assert.Equal(t, "job-tr-1-fb2", stored.JobName)
}

// snapshotStore saves a copy of each TaskRun, as the SQLite store does. The
// memory store keeps the pointer, so it would show later in-memory changes
// that were never saved.
type snapshotStore struct {
	*taskrun.MemoryStore
}

func (s *snapshotStore) Save(ctx context.Context, tr *taskrun.TaskRun) error {
	data, err := json.Marshal(tr)
	if err != nil {
		return err
	}
	var saved taskrun.TaskRun
	if err := json.Unmarshal(data, &saved); err != nil {
		return err
	}
	return s.MemoryStore.Save(ctx, &saved)
}

// TestTournamentRunsAreNotReadopted launches a real tournament, candidates
// and judge, then restarts with every Job still present. Tournament progress
// is held in memory, so none of those runs may be adopted as an ordinary
// task: completing a candidate that way would close the ticket with no
// winner chosen.
func TestTournamentRunsAreNotReadopted(t *testing.T) {
	ctx := context.Background()
	store := &snapshotStore{MemoryStore: taskrun.NewMemoryStore()}
	k8s := fake.NewSimpleClientset()
	cfg := testConfig()
	cfg.CompetitiveExecution = config.CompetitiveExecutionConfig{Enabled: true, DefaultCandidates: 2}
	coordinator := tournament.NewCoordinator(testLogger())
	judge := &capturingEngine{mockEngine: mockEngine{name: "claude-code"}}
	r := NewReconciler(cfg, testLogger(),
		WithEngine(judge),
		WithEngine(&mockEngine{name: "aider"}),
		WithTicketing(newMockTicketing(nil)),
		WithJobBuilder(&mockJobBuilder{}),
		WithK8sClient(k8s),
		WithNamespace("test-ns"),
		WithTaskRunStore(store),
		WithTournamentCoordinator(coordinator),
	)
	ticket := ticketing.Ticket{ID: "TICKET-T", Title: "Pick the best fix", RepoURL: "https://github.com/org/repo"}

	require.NoError(t, r.launchTournament(ctx, ticket))
	runs, err := store.List(ctx)
	require.NoError(t, err)
	require.Len(t, runs, 2)
	tournamentID := runs[0].TournamentID
	require.NotEmpty(t, tournamentID, "candidates must record their tournament")
	for _, tr := range runs {
		_, err := coordinator.OnCandidateComplete(ctx, tournamentID, &tournament.CandidateResult{TaskRunID: tr.ID, Engine: tr.CurrentEngine, Success: true})
		require.NoError(t, err)
	}
	r.launchJudge(ctx, tournamentID)

	judgeRun := r.taskRuns["TICKET-T-judge"]
	require.NotNil(t, judgeRun)
	assert.Equal(t, "claude-code", judgeRun.CurrentEngine)
	assert.Equal(t, judgeRun.ID, judge.lastTask.TaskRunID)
	runs, err = store.List(ctx)
	require.NoError(t, err)
	require.Len(t, runs, 3, "two candidates and a judge")
	for _, tr := range runs {
		assert.Equal(t, tournamentID, tr.TournamentID, "run %s", tr.ID)
	}

	restarted := NewReconciler(cfg, testLogger(), WithTaskRunStore(store), WithK8sClient(k8s), WithNamespace("test-ns"))
	got := restarted.adoptRunningJobs(ctx, runs)

	assert.Equal(t, jobRecoveryCounts{tournament: 3}, got)
	assert.Zero(t, restarted.activeJobCount())
}

// TestTick_HoldsNewWorkUntilRecovered checks that while recovery is
// incomplete no ticket is picked up, because the concurrency limit cannot
// yet see every running Job, and that work resumes once it completes.
func TestTick_HoldsNewWorkUntilRecovered(t *testing.T) {
	ctx := context.Background()
	store := taskrun.NewMemoryStore()
	require.NoError(t, store.Save(ctx, runningRun("tr-old", "OLD-1", "job-old", time.Now())))

	k8s := fake.NewSimpleClientset(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "job-old", Namespace: "test-ns"}})
	apiDown := true
	k8s.PrependReactor("get", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		if apiDown {
			return true, nil, errors.New("api server unavailable")
		}
		return false, nil, nil
	})
	ticket := ticketing.Ticket{ID: "TICKET-1", Title: "Fix the bug", Description: "Login fails", RepoURL: "https://github.com/org/repo", Labels: []string{"osmia"}}
	tb := newMockTicketing([]ticketing.Ticket{ticket})
	r := NewReconciler(testConfig(), testLogger(),
		WithEngine(&mockEngine{name: "claude-code"}),
		WithTicketing(tb),
		WithJobBuilder(&mockJobBuilder{}),
		WithK8sClient(k8s),
		WithNamespace("test-ns"),
		WithTaskRunStore(store),
	)

	assert.False(t, r.tick(ctx, false))
	assert.Empty(t, tb.markedProgress, "no new work while recovery is incomplete")

	apiDown = false
	assert.True(t, r.tick(ctx, false))
	assert.Contains(t, tb.markedProgress, "TICKET-1")
	_, adopted := r.GetTaskRun("OLD-1")
	assert.True(t, adopted)
}

func TestWebhookStartWaitsForRetrySettlement(t *testing.T) {
	ctx := context.Background()
	ticket := ticketing.Ticket{ID: "TICKET-1", Title: "Fix the bug", RepoURL: "https://github.com/org/repo"}
	store := &snapshotStore{MemoryStore: taskrun.NewMemoryStore()}
	old := runningRun("tr-old", ticket.ID+"-1", "job-old", time.Now().Add(-time.Minute))
	old.TicketID = ticket.ID
	old.State = taskrun.StateRetrying
	old.PendingJobName = "job-old-r1"
	require.NoError(t, store.Save(ctx, old))

	backend := newMockTicketing([]ticketing.Ticket{ticket})
	var r *Reconciler
	var deliverWebhook func()
	starts, lookups := 0, 0
	client := recoveryLookupClient{
		Interface: fake.NewSimpleClientset(),
		beforeGet: func(name string) error {
			if name != old.PendingJobName {
				return nil
			}
			lookups++
			if deliverWebhook != nil {
				deliverWebhook()
			}
			assert.Empty(t, backend.markedProgress, "a webhook must not launch work during recovery")
			if lookups == 1 {
				return errors.New("api server unavailable")
			}
			return nil
		},
	}
	r = NewReconciler(testConfig(), testLogger(),
		WithTaskRunStore(store), WithK8sClient(client), WithNamespace("test-ns"),
		WithEngine(&mockEngine{name: "claude-code"}), WithJobBuilder(&mockJobBuilder{}), WithTicketing(backend),
		WithJobsRecovered(func() {
			starts++
			stored, err := store.Get(ctx, old.ID)
			require.NoError(t, err)
			assert.Equal(t, taskrun.StateFailed, stored.State)
			assert.Equal(t, []string{ticket.ID}, backend.markedFailed)
			deliverWebhook = func() { require.NoError(t, r.ProcessTicket(ctx, ticket)) }
		}),
	)

	runThroughRecovery(t, r)

	assert.Equal(t, 2, lookups)
	assert.Equal(t, 1, starts)
	assert.Equal(t, []string{ticket.ID}, backend.markedProgress, "polling picks up the ticket")
}

type recoveryLookupClient struct {
	kubernetes.Interface
	beforeGet func(string) error
}

func (c recoveryLookupClient) BatchV1() batchclient.BatchV1Interface {
	return recoveryLookupBatch{BatchV1Interface: c.Interface.BatchV1(), beforeGet: c.beforeGet}
}

type recoveryLookupBatch struct {
	batchclient.BatchV1Interface
	beforeGet func(string) error
}

func (c recoveryLookupBatch) Jobs(namespace string) batchclient.JobInterface {
	return recoveryLookupJobs{JobInterface: c.BatchV1Interface.Jobs(namespace), beforeGet: c.beforeGet}
}

type recoveryLookupJobs struct {
	batchclient.JobInterface
	beforeGet func(string) error
}

func (c recoveryLookupJobs) Get(ctx context.Context, name string, opts metav1.GetOptions) (*batchv1.Job, error) {
	if err := c.beforeGet(name); err != nil {
		return nil, err
	}
	return c.JobInterface.Get(ctx, name, opts)
}

// TestResolvePreStartApproval_RecordsTicket checks a run launched after an
// approval carries its ticket, so re-adopting it after a restart does not
// rebuild an empty ticket.
func TestResolvePreStartApproval_RecordsTicket(t *testing.T) {
	ctx := context.Background()
	store := &snapshotStore{MemoryStore: taskrun.NewMemoryStore()}
	ticket := ticketing.Ticket{ID: "TICKET-A", Title: "Gated work", Description: "Needs approval", RepoURL: "https://github.com/org/repo", Labels: []string{"osmia-plugins:build"}}
	r := NewReconciler(testConfig(), testLogger(),
		WithEngine(&mockEngine{name: "claude-code"}),
		WithTicketing(newMockTicketing(nil)),
		WithJobBuilder(&mockJobBuilder{}),
		WithK8sClient(fake.NewSimpleClientset()),
		WithNamespace("test-ns"),
		WithTaskRunStore(store),
	)
	tr := taskrun.New("tr-a", "TICKET-A-1", "TICKET-A", "claude-code")
	tr.RepoURL = ticket.RepoURL
	require.NoError(t, tr.Transition(taskrun.StateNeedsHuman))
	r.taskRuns[tr.IdempotencyKey] = tr
	r.ticketCache[ticket.ID] = ticket

	require.NoError(t, r.resolvePreStartApproval(ctx, tr))

	stored, err := store.Get(ctx, "tr-a")
	require.NoError(t, err)
	assert.Equal(t, "Gated work", stored.TicketTitle)
	assert.Equal(t, "Needs approval", stored.TicketDescription)
	assert.Equal(t, ticket.Labels, stored.TicketLabels)
	assert.Equal(t, "https://github.com/org/repo", stored.RepoURL)
}

// TestResolvePodName_RetriesListErrors checks a passing API error while
// listing pods does not end the stream reader: the lookup backs off and tries
// again. Before, the reader exited and nothing restarted it, so the Job's
// result was never read.
func TestResolvePodName_RetriesListErrors(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "agent-pod",
			Namespace: recoveryNamespace,
			Labels:    map[string]string{batchv1.JobNameLabel: "osmia-tr-1"},
		},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name:  "agent",
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}},
	})
	failures := 2
	client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failures == 0 {
			return false, nil, nil
		}
		failures--
		return true, nil, errors.New("api server unavailable")
	})
	r := NewReconciler(&config.Config{}, testLogger(), WithK8sClient(client), WithNamespace(recoveryNamespace))
	r.podLookupBackoff = time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	got, err := r.resolveAgentPod(ctx, "osmia-tr-1")

	require.NoError(t, err)
	assert.Equal(t, "agent-pod", got.Name)
	assert.Zero(t, failures, "both failed lists were retried")
}
