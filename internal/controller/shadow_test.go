package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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
	ktesting "k8s.io/client-go/testing"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
	"github.com/unitaryai/osmia/pkg/plugin/review"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing/shortcut"
)

func TestShadowTicketOutcome(t *testing.T) {
	for _, tt := range []struct {
		name      string
		success   bool
		condition batchv1.JobConditionType
		state     taskrun.State
	}{
		{"success without a branch or merge request", true, batchv1.JobComplete, taskrun.StateSucceeded},
		{"agent reports failure", false, batchv1.JobComplete, taskrun.StateFailed},
		{"failed job with a result", false, batchv1.JobFailed, taskrun.StateFailed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			ticket := ticketing.Ticket{ID: "T-1", Title: "Review logging", RepoURL: "https://github.com/org/repo"}
			backend := newMockTicketing([]ticketing.Ticket{ticket})
			store := openShadowTestStore(t, filepath.Join(t.TempDir(), "taskruns.db"))
			defer func() { require.NoError(t, store.Close()) }()
			k8s := fake.NewSimpleClientset()
			notifier := &shadowTestNotifier{}
			reviewer := &shadowTestReviewer{}
			r := newShadowTestReconciler(backend, store, k8s, WithNotifier(notifier), WithReviewBackend(reviewer))

			require.NoError(t, r.reconcileOnce(ctx))
			raw := fmt.Sprintf(`{"success":%t,"summary":"checked logging","tests_passed":4,"answer":{"files":2}}`, tt.success)
			setShadowJobOutcome(t, k8s, tt.condition, raw)

			require.NoError(t, r.reconcileOnce(ctx))
			require.NoError(t, r.reconcileOnce(ctx))
			runs, err := store.ListByTicketID(ctx, ticket.ID)
			require.NoError(t, err)
			require.Len(t, runs, 1)
			run := runs[0]
			assert.True(t, run.Shadow)
			assert.Equal(t, tt.state, run.State)
			require.NotNil(t, run.Result)
			assert.Equal(t, tt.success, run.Result.Success)
			assert.Equal(t, "checked logging", run.Result.Summary)
			assert.JSONEq(t, raw, string(run.Result.RawResult))
			assert.Empty(t, run.Result.BranchName)
			assert.Empty(t, run.Result.MergeRequestURL)
			assert.Zero(t, reviewer.calls)
			assert.Empty(t, backend.markedProgress)
			assert.Empty(t, backend.markedComplete)
			assert.Empty(t, backend.markedFailed)
			assert.Empty(t, backend.comments)
			assert.Equal(t, []string{"[Shadow run] Review logging", "[Shadow run] Review logging"}, notifier.titles)
			created, err := k8s.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			assert.Len(t, created.Items, 1)
		})
	}
}

func TestShadowTicketDeduplicatesAfterRestart(t *testing.T) {
	ctx := t.Context()
	ticket := ticketing.Ticket{ID: "T-1", Title: "Review logging", RepoURL: "https://github.com/org/repo"}
	backend := newMockTicketing([]ticketing.Ticket{ticket})
	path := filepath.Join(t.TempDir(), "taskruns.db")
	store := openShadowTestStore(t, path)
	k8s := fake.NewSimpleClientset()
	r := newShadowTestReconciler(backend, store, k8s)

	var reservationAtCreate *taskrun.TaskRun
	k8s.PrependReactor("create", "jobs", func(action ktesting.Action) (bool, runtime.Object, error) {
		job := action.(ktesting.CreateAction).GetObject().(*batchv1.Job)
		runs, err := store.ListByTicketID(ctx, ticket.ID)
		require.NoError(t, err)
		require.Len(t, runs, 1)
		reservationAtCreate = runs[0]
		assert.Equal(t, taskrun.StateReserved, reservationAtCreate.State)
		assert.Equal(t, job.Name, reservationAtCreate.JobName)
		return false, nil, nil
	})
	require.NoError(t, r.reconcileOnce(ctx))
	require.NoError(t, r.reconcileOnce(ctx))
	require.NoError(t, r.ProcessTicket(ctx, ticket))
	require.NotNil(t, reservationAtCreate)
	// Restore the state that would survive a crash immediately after Job creation.
	require.NoError(t, store.Save(ctx, reservationAtCreate))
	setShadowJobOutcome(t, k8s, batchv1.JobComplete, `{"success":true,"summary":"recovered result"}`)
	require.NoError(t, store.Close())

	// The Job and SQLite file outlive the reconciler and its in-memory maps.
	reopened := openShadowTestStore(t, path)
	defer func() { require.NoError(t, reopened.Close()) }()
	restarted := newShadowTestReconciler(backend, reopened, k8s)
	require.True(t, restarted.tick(ctx, false))
	runs, err := reopened.ListByTicketID(ctx, ticket.ID)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.Equal(t, taskrun.StateSucceeded, runs[0].State)
	require.NotNil(t, runs[0].Result)
	assert.Equal(t, "recovered result", runs[0].Result.Summary)
	assert.Empty(t, backend.markedComplete)
	require.NoError(t, restarted.ProcessTicket(ctx, ticket))

	var creates int
	for _, action := range k8s.Actions() {
		if action.Matches("create", "jobs") {
			creates++
		}
	}
	assert.Equal(t, 1, creates)
}

func openShadowTestStore(t *testing.T, path string) *taskrun.SQLiteStore {
	t.Helper()
	store, err := taskrun.NewSQLiteStore(t.Context(), path, testLogger())
	require.NoError(t, err)
	return store
}

func newShadowTestReconciler(backend ticketing.Backend, store *taskrun.SQLiteStore, k8s *fake.Clientset, extra ...ReconcilerOption) *Reconciler {
	cfg := testConfig()
	cfg.Engines.Default = "codex"
	cfg.Shadow = true
	cfg.CodeReview = config.CodeReviewConfig{Enabled: true}
	cfg.GuardRails.ApprovalGates = []string{"pre_start", "pre_merge"}
	opts := []ReconcilerOption{
		WithTicketing(backend), WithTaskRunStore(store), WithK8sClient(k8s),
		WithNamespace("test-ns"), WithEngine(&mockEngine{name: "codex"}), WithJobBuilder(&mockJobBuilder{}),
	}
	return NewReconciler(cfg, testLogger(), append(opts, extra...)...)
}

type shadowTestReviewer struct {
	review.Backend
	calls int
}

func (r *shadowTestReviewer) ReviewDiff(context.Context, string, string) (*review.GateResult, error) {
	r.calls++
	return &review.GateResult{}, nil
}

type shadowTestNotifier struct {
	spyNotifier
	titles []string
}

func (n *shadowTestNotifier) NotifyStart(_ context.Context, ticket ticketing.Ticket) (string, error) {
	n.titles = append(n.titles, ticket.Title)
	return "thread", nil
}

func (n *shadowTestNotifier) NotifyComplete(_ context.Context, ticket ticketing.Ticket, _ engine.TaskResult, _ string) error {
	n.titles = append(n.titles, ticket.Title)
	return nil
}

func setShadowJobOutcome(t *testing.T, k8s *fake.Clientset, condition batchv1.JobConditionType, result string) {
	t.Helper()
	ctx := t.Context()
	jobs := k8s.BatchV1().Jobs("test-ns")
	list, err := jobs.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 1)
	job := &list.Items[0]
	job.UID = "agent-job"
	job, err = jobs.Update(ctx, job, metav1.UpdateOptions{})
	require.NoError(t, err)
	addShadowPod(t, k8s, job, "real-agent", true, result, condition)
	job.Status.Conditions = []batchv1.JobCondition{{Type: condition, Status: corev1.ConditionTrue}}
	_, err = jobs.UpdateStatus(ctx, job, metav1.UpdateOptions{})
	require.NoError(t, err)
}

func addShadowPod(t *testing.T, k8s *fake.Clientset, job *batchv1.Job, name string, owned bool, result string, condition batchv1.JobConditionType) {
	t.Helper()
	ref := metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))
	if !owned {
		ref.UID = "different-job"
	}
	phase, exit := corev1.PodSucceeded, int32(0)
	if condition == batchv1.JobFailed {
		phase, exit = corev1.PodFailed, 1
	}
	_, err := k8s.CoreV1().Pods("test-ns").Create(t.Context(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{batchv1.JobNameLabel: job.Name}, OwnerReferences: []metav1.OwnerReference{*ref}},
		Status: corev1.PodStatus{Phase: phase, ContainerStatuses: []corev1.ContainerStatus{{
			Name: "agent", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: result, ExitCode: exit}},
		}}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
}

func TestShadowResultRetriesAndSelectsOwnedTerminalPod(t *testing.T) {
	store := openShadowTestStore(t, filepath.Join(t.TempDir(), "taskruns.db"))
	defer func() { require.NoError(t, store.Close()) }()
	k8s := fake.NewSimpleClientset()
	reconciler := newShadowTestReconciler(newMockTicketing(nil), store, k8s)
	ticket := ticketing.Ticket{ID: "42", Title: "Read logs", RepoURL: "https://github.com/org/repo"}
	require.NoError(t, reconciler.ProcessTicket(t.Context(), ticket))
	setShadowJobOutcome(t, k8s, batchv1.JobComplete, `{"success":false,"summary":"agent failed"}`)
	jobs, err := k8s.BatchV1().Jobs("test-ns").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	addShadowPod(t, k8s, &jobs.Items[0], "aaa-unowned", false, `{"success":true,"summary":"wrong owner"}`, batchv1.JobComplete)
	addShadowPod(t, k8s, &jobs.Items[0], "aab-failed", true, `{"success":false,"summary":"wrong attempt"}`, batchv1.JobFailed)

	calls := 0
	k8s.PrependReactor("list", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
		calls++
		if calls == 1 {
			return true, nil, errors.New("temporary pod API failure")
		}
		return false, nil, nil
	})
	require.True(t, reconciler.tick(t.Context(), true))
	runs, err := store.ListByTicketID(t.Context(), ticket.ID)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, taskrun.StateRunning, runs[0].State)
	require.True(t, reconciler.tick(t.Context(), true))
	run, err := store.Get(t.Context(), runs[0].ID)
	require.NoError(t, err)
	assert.Equal(t, taskrun.StateFailed, run.State)
	require.NotNil(t, run.Result)
	assert.Equal(t, "agent failed", run.Result.Summary)
}

func TestShadowRejectsInvalidResults(t *testing.T) {
	for _, payload := range []string{"", `{"summary":"missing success"}`, "{"} {
		t.Run(fmt.Sprintf("payload length %d", len(payload)), func(t *testing.T) {
			store := openShadowTestStore(t, filepath.Join(t.TempDir(), "taskruns.db"))
			defer func() { require.NoError(t, store.Close()) }()
			k8s := fake.NewSimpleClientset()
			reconciler := newShadowTestReconciler(newMockTicketing(nil), store, k8s)
			require.NoError(t, reconciler.ProcessTicket(t.Context(), ticketing.Ticket{
				ID: "42", Title: "Read logs", RepoURL: "https://github.com/org/repo",
			}))
			setShadowJobOutcome(t, k8s, batchv1.JobComplete, payload)
			require.True(t, reconciler.tick(t.Context(), true))
			runs, err := store.List(t.Context())
			require.NoError(t, err)
			require.Len(t, runs, 1)
			require.Equal(t, taskrun.StateFailed, runs[0].State)
			require.NotNil(t, runs[0].Result)
			assert.Contains(t, runs[0].Result.Summary, "shadow result")
		})
	}
}

func TestShadowJobMissingAfterRestart(t *testing.T) {
	store := openShadowTestStore(t, filepath.Join(t.TempDir(), "taskruns.db"))
	defer func() { require.NoError(t, store.Close()) }()
	k8s := fake.NewSimpleClientset()
	backend := newMockTicketing(nil)
	reconciler := newShadowTestReconciler(backend, store, k8s)
	require.NoError(t, reconciler.ProcessTicket(t.Context(), ticketing.Ticket{
		ID: "42", Title: "Read logs", RepoURL: "https://github.com/org/repo",
	}))
	runs, err := store.List(t.Context())
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.NoError(t, k8s.BatchV1().Jobs("test-ns").Delete(t.Context(), runs[0].JobName, metav1.DeleteOptions{}))
	runs[0].State = taskrun.StateReserved
	runs[0].UpdatedAt = time.Now().Add(-time.Hour)
	require.NoError(t, store.Save(t.Context(), runs[0]))

	restarted := newShadowTestReconciler(backend, store, k8s)
	require.True(t, restarted.tick(t.Context(), false))
	run, err := store.Get(t.Context(), runs[0].ID)
	require.NoError(t, err)
	require.Equal(t, taskrun.StateFailed, run.State)
	require.NotNil(t, run.Result)
	assert.Contains(t, run.Result.Summary, "interrupted")
}

func TestShadowStartupPreservesLiveRunWrites(t *testing.T) {
	store := openShadowTestStore(t, filepath.Join(t.TempDir(), "taskruns.db"))
	defer func() { require.NoError(t, store.Close()) }()
	k8s := fake.NewSimpleClientset()
	backend := newMockTicketing(nil)
	live := newShadowTestReconciler(backend, store, k8s)
	live.config.Shadow = false
	live.config.GuardRails.ApprovalGates = nil
	require.NoError(t, live.ProcessTicket(t.Context(), ticketing.Ticket{
		ID: "42", Title: "Read logs", RepoURL: "https://github.com/org/repo",
	}))
	setShadowJobOutcome(t, k8s, batchv1.JobComplete, "")
	restarted := newShadowTestReconciler(backend, store, k8s)
	restarted.config.GuardRails.ApprovalGates = nil
	require.True(t, restarted.tick(t.Context(), false))
	assert.Equal(t, []string{"42"}, backend.markedComplete)
}

type shadowCredentialEngine struct {
	mockEngine
	config         engine.EngineConfig
	requiredSecret string
}

func (e *shadowCredentialEngine) BuildExecutionSpec(task engine.Task, cfg engine.EngineConfig) (*engine.ExecutionSpec, error) {
	e.config = cfg
	spec, err := e.mockEngine.BuildExecutionSpec(task, cfg)
	if e.requiredSecret != "" {
		spec.SecretKeyRefs = map[string]engine.SecretKeyRef{"REPO_CREDENTIAL": {SecretName: e.requiredSecret, Key: "token"}}
	}
	return spec, err
}

func TestShadowDispatchWithholdsControllerCredentials(t *testing.T) {
	for _, requiredSecret := range []string{"", "scm-token"} {
		t.Run(fmt.Sprintf("engine requires credentials %t", requiredSecret != ""), func(t *testing.T) {
			store := openShadowTestStore(t, filepath.Join(t.TempDir(), "taskruns.db"))
			defer func() { require.NoError(t, store.Close()) }()
			k8s := fake.NewSimpleClientset()
			eng := &shadowCredentialEngine{mockEngine: mockEngine{name: "codex"}, requiredSecret: requiredSecret}
			reconciler := newShadowTestReconciler(newMockTicketing(nil), store, k8s, WithEngine(eng), WithNotifier(&shadowTestNotifier{}))
			reconciler.config.SCM = config.SCMConfig{Backend: "github", Config: map[string]any{"token_secret": "scm-token"}}
			reconciler.config.Notifications.Channels = []config.ChannelConfig{{Backend: "slack", Config: map[string]any{
				"token_secret": "slack-token", "channel_id": "channel",
			}}}
			err := reconciler.ProcessTicket(t.Context(), ticketing.Ticket{
				ID: "42", Title: "Read logs", RepoURL: "https://github.com/org/repo",
			})
			assert.Empty(t, eng.config.SecretKeyRefs)
			assert.Empty(t, eng.config.Env)
			jobs, listErr := k8s.BatchV1().Jobs("test-ns").List(t.Context(), metav1.ListOptions{})
			require.NoError(t, listErr)
			if requiredSecret == "" {
				require.NoError(t, err)
				assert.Len(t, jobs.Items, 1)
			} else {
				require.ErrorContains(t, err, "shadow mode")
				assert.Empty(t, jobs.Items)
			}
		})
	}
}

func TestShadowDispatchUsesOnlyPermittedCommandSecretRefs(t *testing.T) {
	for _, tt := range []struct {
		name, engineName, secretName, configuredKey string
		envName                                     string
		wantJob                                     bool
	}{
		{name: "matching operator ref", engineName: command.Name, secretName: "tool-auth", configuredKey: "token", wantJob: true},
		{name: "ticketing secret", engineName: command.Name, secretName: "ticketing-auth", configuredKey: "token"},
		{name: "review secret", engineName: command.Name, secretName: "review-auth", configuredKey: "token"},
		{name: "telegram secret", engineName: command.Name, secretName: "telegram-auth", configuredKey: "token"},
		{name: "non-command ref", engineName: "codex", secretName: "tool-auth", configuredKey: "token"},
		{name: "different key", engineName: command.Name, secretName: "tool-auth", configuredKey: "other-key"},
		{name: "model name does not exempt an unconfigured command ref", engineName: command.Name, secretName: "tool-auth", envName: "ANTHROPIC_API_KEY"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			store := openShadowTestStore(t, filepath.Join(t.TempDir(), "taskruns.db"))
			defer func() { require.NoError(t, store.Close()) }()
			k8s := fake.NewSimpleClientset()
			envName := tt.envName
			if envName == "" {
				envName = "REPO_CREDENTIAL"
			}
			ref := engine.SecretKeyRef{SecretName: tt.secretName, Key: "token"}
			cfg := command.Config{
				Image: "tool:v1", Command: []string{"tool", "apply"}, ShadowCommand: []string{"tool", "check"},
			}
			if tt.configuredKey != "" {
				cfg.SecretKeyRefs = map[string]engine.SecretKeyRef{envName: {SecretName: tt.secretName, Key: tt.configuredKey}}
			}
			var eng engine.ExecutionEngine
			if tt.engineName == command.Name {
				engineCfg := cfg
				engineCfg.SecretKeyRefs = map[string]engine.SecretKeyRef{envName: ref}
				eng = command.New(engineCfg)
			} else {
				eng = &shadowCredentialEngine{mockEngine: mockEngine{name: tt.engineName}, requiredSecret: tt.secretName}
			}
			r := newShadowTestReconciler(newMockTicketing(nil), store, k8s,
				WithEngine(eng), WithJobBuilder(jobbuilder.NewJobBuilder("test-ns")))
			defer r.stopEarly()
			r.config.Engines.Default = tt.engineName
			r.config.Engines.Command = &cfg
			r.config.Ticketing.Config = map[string]any{"token_secret": "ticketing-auth"}
			r.config.Review = config.ReviewConfig{Backend: "coderabbit", Config: map[string]any{"api_key_secret": "review-auth"}}
			r.config.Notifications.Channels = []config.ChannelConfig{{Backend: "telegram", Config: map[string]any{"token_secret": "telegram-auth"}}}

			err := r.ProcessTicket(ctx, ticketing.Ticket{ID: "42", Title: "Read logs", RepoURL: "https://gitlab.com/team/repo"})
			jobs, listErr := k8s.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{})
			require.NoError(t, listErr)
			if !tt.wantJob {
				require.ErrorContains(t, err, "outside the model credentials allowed in shadow mode")
				require.Empty(t, jobs.Items)
				return
			}

			require.NoError(t, err)
			require.Len(t, jobs.Items, 1)
			agent := jobs.Items[0].Spec.Template.Spec.Containers[0]
			require.Empty(t, agent.EnvFrom)
			for _, env := range agent.Env {
				if env.Name == envName {
					require.NotNil(t, env.ValueFrom)
					require.NotNil(t, env.ValueFrom.SecretKeyRef)
					assert.Equal(t, ref.SecretName, env.ValueFrom.SecretKeyRef.Name)
					assert.Equal(t, ref.Key, env.ValueFrom.SecretKeyRef.Key)
					return
				}
			}
			t.Fatal("job is missing the configured secret key reference")
		})
	}
}

func TestShadowTicketIdentityMatchesNativeIntakeAndSeparatesProviders(t *testing.T) {
	store := openShadowTestStore(t, filepath.Join(t.TempDir(), "taskruns.db"))
	defer func() { require.NoError(t, store.Close()) }()
	k8s := fake.NewSimpleClientset()
	polled := ticketing.Ticket{ID: "42", Title: "Check logs", TicketType: "story", RepoURL: "https://github.com/org/repo", ExternalURL: "https://app.shortcut.com/team/story/42/old-title"}
	backend := &namedShadowTicketing{mockTicketing: newMockTicketing([]ticketing.Ticket{polled}), workspace: "team-id", story: polled}
	reconciler := newShadowTestReconciler(backend, store, k8s)
	require.True(t, reconciler.tick(t.Context(), false))

	webhook := ticketing.Ticket{ID: polled.ID}
	require.NoError(t, reconciler.ProcessWebhookTicket(t.Context(), "shortcut", webhook))
	require.Zero(t, backend.fetches, "a duplicate webhook does not need to fetch the story")
	other := &namedShadowTicketing{mockTicketing: newMockTicketing(nil), workspace: "other-team-id", story: polled}
	otherReconciler := newShadowTestReconciler(other, store, k8s)
	require.NoError(t, otherReconciler.ProcessWebhookTicket(t.Context(), "shortcut", webhook))
	require.Equal(t, 1, other.fetches)
	require.NoError(t, reconciler.ProcessWebhookTicket(t.Context(), "generic", polled))

	runs, err := store.List(t.Context())
	require.NoError(t, err)
	assert.Len(t, runs, 3)
}

type namedShadowTicketing struct {
	*mockTicketing
	workspace string
	story     ticketing.Ticket
	fetches   int
}

func (b *namedShadowTicketing) WorkspaceID(context.Context) (string, error) {
	return b.workspace, nil
}

func (b *namedShadowTicketing) GetTicket(context.Context, string) (ticketing.Ticket, error) {
	b.fetches++
	return b.story, nil
}

func (*namedShadowTicketing) Name() string { return "shortcut" }

func TestShadowRecoversJobWhenCreateResponseIsLost(t *testing.T) {
	store := openShadowTestStore(t, filepath.Join(t.TempDir(), "taskruns.db"))
	defer func() { require.NoError(t, store.Close()) }()
	k8s := fake.NewSimpleClientset()
	var delayed ktesting.CreateAction
	k8s.PrependReactor("create", "jobs", func(action ktesting.Action) (bool, runtime.Object, error) {
		delayed = action.(ktesting.CreateAction)
		return true, nil, apierrors.NewTimeoutError("response lost", 0)
	})
	r := newShadowTestReconciler(newMockTicketing(nil), store, k8s)

	require.Error(t, r.ProcessTicket(t.Context(), ticketing.Ticket{ID: "42", Title: "Read logs", RepoURL: "https://github.com/org/repo"}))
	require.False(t, r.tick(t.Context(), true))
	pending, err := store.List(t.Context())
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, taskrun.StateReserved, pending[0].State)
	require.NotNil(t, delayed)
	require.NoError(t, k8s.Tracker().Create(delayed.GetResource(), delayed.GetObject(), delayed.GetNamespace()))
	setShadowJobOutcome(t, k8s, batchv1.JobComplete, `{"success":true,"summary":"created despite timeout"}`)
	require.True(t, r.tick(t.Context(), false))
	runs, err := store.List(t.Context())
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, taskrun.StateSucceeded, runs[0].State)
	require.NotNil(t, runs[0].Result)
	assert.Equal(t, "created despite timeout", runs[0].Result.Summary)
}

func TestShadowShortcutPollsUntilLaunchSlotFilled(t *testing.T) {
	const firstStory = "https://app.shortcut.com/team/story/1/first"
	cursors := make(chan string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/member":
			_, _ = fmt.Fprint(w, `{"workspace2":{"id":"team-id"}}`)
			return
		case "/api/v3/stories/1":
			_, _ = fmt.Fprint(w, `{"id":1,"name":"First task","description":"https://github.com/org/repo"}`)
			return
		}
		cursor := r.URL.Query().Get("cursor")
		cursors <- cursor
		switch cursor {
		case "":
			_, _ = fmt.Fprintf(w, `{"data":[{"id":1,"app_url":%q}],"next":"/api/v3/search/stories?cursor=second"}`, firstStory)
		case "second":
			_, _ = fmt.Fprint(w, `{"data":[{"id":2,"name":"next task","app_url":"https://app.shortcut.com/team/story/2/next","description":"https://github.com/org/repo"}],"next":"/api/v3/search/stories?cursor=third"}`)
		default:
			t.Error("polled beyond the filled launch slot")
		}
	}))
	defer server.Close()
	backend := shortcut.NewShortcutBackend("test", 500, testLogger(), shortcut.WithBaseURL(server.URL+"/api/v3"))
	store := openShadowTestStore(t, filepath.Join(t.TempDir(), "taskruns.db"))
	defer func() { require.NoError(t, store.Close()) }()
	k8s := fake.NewSimpleClientset()
	r := newShadowTestReconciler(backend, store, k8s)
	r.config.GuardRails.MaxConcurrentJobs = 1
	require.NoError(t, r.ProcessWebhookTicket(t.Context(), "shortcut", ticketing.Ticket{ID: "1"}))
	setShadowJobOutcome(t, k8s, batchv1.JobComplete, `{"success":true,"summary":"done"}`)
	require.True(t, r.tick(t.Context(), true))
	require.True(t, r.tick(t.Context(), true))

	close(cursors)
	var requests []string
	for cursor := range cursors {
		requests = append(requests, cursor)
	}
	assert.Equal(t, []string{"", "second"}, requests)
	runs, err := store.ListByTicketID(t.Context(), "2")
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, taskrun.StateRunning, runs[0].State)
}

type failShadowRunningSave struct {
	*taskrun.SQLiteStore
	failed bool
}

func (s *failShadowRunningSave) Save(ctx context.Context, tr *taskrun.TaskRun) error {
	if tr.State == taskrun.StateRunning && !s.failed {
		s.failed = true
		return errors.New("temporary task store error")
	}
	return s.SQLiteStore.Save(ctx, tr)
}

func TestShadowRecoversAfterReservationUpdateFails(t *testing.T) {
	store := openShadowTestStore(t, filepath.Join(t.TempDir(), "taskruns.db"))
	defer func() { require.NoError(t, store.Close()) }()
	k8s := fake.NewSimpleClientset()
	failing := &failShadowRunningSave{SQLiteStore: store}
	r := newShadowTestReconciler(newMockTicketing(nil), store, k8s, WithTaskRunStore(failing))

	_ = r.ProcessTicket(t.Context(), ticketing.Ticket{ID: "42", Title: "Read logs", RepoURL: "https://github.com/org/repo"})
	require.True(t, failing.failed)
	require.True(t, r.tick(t.Context(), true))
	runs, err := store.List(t.Context())
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, taskrun.StateRunning, runs[0].State)
}

func TestShadowWaitsForTerminatingPodAndKeepsJobFailure(t *testing.T) {
	for _, engineName := range []string{"codex", command.Name} {
		t.Run(engineName, func(t *testing.T) {
			checkShadowWaitForTerminatingPod(t, engineName)
		})
	}
}

func checkShadowWaitForTerminatingPod(t *testing.T, engineName string) {
	t.Helper()
	ctx := t.Context()
	store := openShadowTestStore(t, filepath.Join(t.TempDir(), "taskruns.db"))
	defer func() { require.NoError(t, store.Close()) }()
	k8s := fake.NewSimpleClientset()
	r := newShadowTestReconciler(newMockTicketing(nil), store, k8s)
	defer r.stopEarly()
	if engineName == command.Name {
		cfg := command.Config{Image: "tool:v1", Command: []string{"tool", "apply"}, ShadowCommand: []string{"tool", "check"}}
		r.config.Engines.Default = command.Name
		r.config.Engines.Command = &cfg
		WithEngine(command.New(cfg))(r)
	}
	require.NoError(t, r.ProcessTicket(ctx, ticketing.Ticket{ID: "42", Title: "Read logs", RepoURL: "https://github.com/org/repo"}))
	jobs := k8s.BatchV1().Jobs("test-ns")
	list, err := jobs.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 1)
	job := &list.Items[0]
	job.UID = "job-uid"
	const reason = "job exceeded its active deadline"
	job.Status.Conditions = []batchv1.JobCondition{{
		Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
		LastTransitionTime: metav1.Now(), Message: reason,
	}}
	job, err = jobs.Update(ctx, job, metav1.UpdateOptions{})
	require.NoError(t, err)
	terminating := metav1.Now()
	_, err = k8s.CoreV1().Pods("test-ns").Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "terminating", DeletionTimestamp: &terminating,
			Labels:          map[string]string{batchv1.JobNameLabel: job.Name, batchv1.ControllerUidLabel: string(job.UID)},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	require.True(t, r.tick(ctx, true))
	runs, err := store.List(ctx)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.Equal(t, taskrun.StateRunning, runs[0].State)

	job.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Hour))
	_, err = jobs.UpdateStatus(ctx, job, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.True(t, r.tick(ctx, true))
	run, err := store.Get(ctx, runs[0].ID)
	require.NoError(t, err)
	require.Equal(t, taskrun.StateFailed, run.State)
	require.NotNil(t, run.Result)
	assert.Equal(t, reason, run.Result.Summary)
}
