package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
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
	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/sandboxbuilder"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/webhook"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
	"github.com/unitaryai/osmia/pkg/plugin/review"
	"github.com/unitaryai/osmia/pkg/plugin/scm"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing/shortcut"
)

func TestShadowTicketOutcome(t *testing.T) {
	for _, tt := range []struct {
		name    string
		payload string
		state   taskrun.State
	}{
		{"success without a branch or merge request", `{"success":true,"summary":"checked logging","answer":{"files":2}}`, taskrun.StateSucceeded},
		{"agent reports failure", `{"success":false,"summary":"check failed"}`, taskrun.StateFailed},
		{"invalid result", `{"summary":"missing success"}`, taskrun.StateFailed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			ticket := ticketing.Ticket{ID: "T-1", Title: "Review logging", RepoURL: "https://github.com/org/repo"}
			backend := newMockTicketing([]ticketing.Ticket{ticket})
			store := newShadowTestStore(t)
			k8s := fake.NewSimpleClientset()
			reviewer := &shadowTestReviewer{}
			r := newShadowTestReconciler(backend, store, k8s, WithReviewBackend(reviewer))

			require.True(t, r.tick(ctx, false))
			setShadowJobOutcome(t, k8s, batchv1.JobComplete, tt.payload)

			require.True(t, r.tick(ctx, false))
			runs, err := store.ListByTicketID(ctx, ticket.ID)
			require.NoError(t, err)
			require.Len(t, runs, 1)
			run := runs[0]
			assert.True(t, run.Shadow)
			assert.Equal(t, tt.state, run.State)
			require.NotNil(t, run.Result)
			if tt.state == taskrun.StateSucceeded {
				assert.JSONEq(t, tt.payload, string(run.Result.RawResult))
			}
			assert.Zero(t, reviewer.calls)
			assert.Empty(t, backend.markedProgress)
			assert.Empty(t, backend.markedComplete)
			assert.Empty(t, backend.markedFailed)
			assert.Empty(t, backend.comments)
		})
	}
}

func TestShadowIntakeRetriesCorrectedTicket(t *testing.T) {
	for _, name := range []string{"fresh rejection", "persisted intake failure"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			ticket := ticketing.Ticket{ID: "42", Title: "Check logs"}
			backend := newMockTicketing(nil)
			store := newShadowTestStore(t)
			k8s := fake.NewSimpleClientset()
			r := newShadowTestReconciler(backend, store, k8s)

			if name == "persisted intake failure" {
				id, err := r.shadowRunID(ctx, backend.Name(), ticket)
				require.NoError(t, err)
				run, err := newShadowTaskRun(id, ticket, "")
				require.NoError(t, err)
				require.NoError(t, run.Transition(taskrun.StateFailed))
				require.NoError(t, store.Save(ctx, run))
			} else {
				require.Error(t, r.ProcessTicket(ctx, ticket))
				runs, err := store.ListByTicketID(ctx, ticket.ID)
				require.NoError(t, err)
				require.Empty(t, runs)
			}
			ticket.RepoURL = "https://github.com/org/repo"
			restarted := newShadowTestReconciler(backend, store, k8s)
			require.NoError(t, restarted.ProcessTicket(ctx, ticket))
			jobs, err := k8s.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			require.Len(t, jobs.Items, 1)
			assert.Empty(t, backend.markedProgress)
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
	require.True(t, r.tick(ctx, false))
	require.NotNil(t, reservationAtCreate)
	// Restore the state that would survive a crash immediately after Job creation.
	require.NoError(t, store.Save(ctx, reservationAtCreate))
	setShadowJobOutcome(t, k8s, batchv1.JobComplete, `{"success":true,"summary":"recovered result"}`)
	require.NoError(t, store.Close())

	// The Job and SQLite file outlive the reconciler and its in-memory maps.
	reopened := openShadowTestStore(t, path)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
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

func newShadowTestStore(t *testing.T) *taskrun.SQLiteStore {
	t.Helper()
	store := openShadowTestStore(t, filepath.Join(t.TempDir(), "taskruns.db"))
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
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
	job.Status.Conditions = []batchv1.JobCondition{{Type: condition, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}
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
	store := newShadowTestStore(t)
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

func TestShadowJobMissingAfterRestart(t *testing.T) {
	store := newShadowTestStore(t)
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
}

func TestShadowStartupWaitsForLiveJobWithoutAdoptingIt(t *testing.T) {
	for _, tt := range []struct {
		name  string
		state taskrun.State
	}{
		{name: "running ticket job", state: taskrun.StateRunning},
		{name: "submitted follow-up with a queued claim", state: taskrun.StateQueued},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := newShadowTestStore(t)
			k8s := fake.NewSimpleClientset()
			backend := newMockTicketing(nil)
			live := newShadowTestReconciler(backend, store, k8s)
			live.config.Shadow = false
			live.config.GuardRails.ApprovalGates = nil
			require.NoError(t, live.ProcessTicket(t.Context(), ticketing.Ticket{
				ID: "42", Title: "Read logs", RepoURL: "https://github.com/org/repo",
			}))
			runs, err := store.List(t.Context())
			require.NoError(t, err)
			require.Len(t, runs, 1)
			if tt.state == taskrun.StateQueued {
				runs[0].State = tt.state
				runs[0].ReviewPRURL = mr256
				require.NoError(t, store.Save(t.Context(), runs[0]))
			}
			restarted := newShadowTestReconciler(backend, store, k8s)
			restarted.config.GuardRails.ApprovalGates = nil
			restarted.config.GuardRails.MaxConcurrentJobs = 1
			next := ticketing.Ticket{
				ID: "43", Title: "Next ticket", RepoURL: "https://github.com/org/repo",
			}
			recovered := restarted.tick(t.Context(), false)
			require.ErrorIs(t, restarted.AdmitWebhookTicket(t.Context(), "github", next), webhook.ErrTicketsNotReady)
			require.False(t, recovered)
			setShadowJobOutcome(t, k8s, batchv1.JobComplete, "")
			require.True(t, restarted.tick(t.Context(), false))
			assert.Empty(t, backend.markedComplete)
			runs, err = store.List(t.Context())
			require.NoError(t, err)
			require.Len(t, runs, 1)
			assert.Equal(t, tt.state, runs[0].State)
			require.NoError(t, restarted.AdmitWebhookTicket(t.Context(), "github", next))
		})
	}
}

func TestShadowSkipsReviewCommentOnOldPR(t *testing.T) {
	const branch = "feature/widget"
	store := newShadowTestStore(t)
	k8s := fake.NewSimpleClientset()
	poller := reviewpoller.New(config.ReviewResponseConfig{Enabled: true}, nil, testLogger())
	backend := &commandReviewSCM{status: scm.PullRequest{State: "open", BranchName: branch, SourceRepoURL: repo}}
	r := newShadowTestReconciler(newMockTicketing(nil), store, k8s, WithReviewPoller(poller), WithSCMBackend(backend))
	origin := succeeded("original", mr256, time.Now().Add(-time.Hour))
	origin.Engine, origin.CurrentEngine = "codex", "codex"
	origin.RepoURL, origin.Result.BranchName = repo, branch
	require.NoError(t, store.Save(t.Context(), origin))

	r.restoreReviewTracking(t.Context())
	assert.False(t, poller.IsTracked(mr256))

	// Exercise dispatch with the request an actionable comment would produce.
	req := reviewpoller.FollowUpRequest{
		PRURL: mr256, BranchName: branch, SourceRepoURL: repo, ReplyToComments: true,
		Comments: []reviewpoller.ClassifiedComment{{ReviewComment: scm.ReviewComment{
			ID: "1", Body: "Please fix the error handling",
		}}},
	}
	_, err := r.validateReviewFollowUp(t.Context(), &req)
	require.NoError(t, err)
	assert.False(t, r.processFollowUpTask(t.Context(), req))
	jobs, err := k8s.BatchV1().Jobs("test-ns").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, jobs.Items)
	assert.Empty(t, backend.replies)
}

func TestSandboxPromptRendersModelRefOnlyInShadow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		shadow bool
	}{
		{name: "shadow", shadow: true},
		{name: "live"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k8s := fake.NewSimpleClientset()
			eng := &shadowCredentialEngine{
				mockEngine: mockEngine{name: "codex"},
				secretRefs: map[string]engine.SecretKeyRef{
					"OPENAI_API_KEY": {SecretName: "model-credentials", Key: "api-key"},
				},
			}
			r := newShadowTestReconciler(newMockTicketing(nil), newShadowTestStore(t), k8s,
				WithEngine(eng), WithJobBuilder(sandboxbuilder.New("test-ns", config.SandboxConfig{})))
			r.config.Shadow = tc.shadow
			r.config.GuardRails.ApprovalGates = nil

			require.NoError(t, r.ProcessTicket(t.Context(), ticketing.Ticket{ID: "42", RepoURL: "https://github.com/org/repo"}))
			jobs, err := k8s.BatchV1().Jobs("test-ns").List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			require.Len(t, jobs.Items, 1)
			container := jobs.Items[0].Spec.Template.Spec.Containers[0]
			var refs []string
			for _, env := range container.Env {
				if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil {
					refs = append(refs, env.Name)
				}
			}
			if tc.shadow {
				assert.Equal(t, []string{"OPENAI_API_KEY"}, refs)
				assert.Empty(t, container.EnvFrom)
			} else {
				assert.Empty(t, refs)
			}
		})
	}
}

func TestShadowSandboxRefusesNonModelCommandRef(t *testing.T) {
	k8s := fake.NewSimpleClientset()
	cfg := command.Config{
		Image: "tool:v1", Command: []string{"tool", "apply"}, ShadowCommand: []string{"tool", "check"},
		SecretKeyRefs: map[string]engine.SecretKeyRef{"TOOL_KEY": {SecretName: "tool-auth", Key: "key"}},
	}
	r := newShadowTestReconciler(newMockTicketing(nil), newShadowTestStore(t), k8s, WithEngine(command.New(cfg)),
		WithJobBuilder(sandboxbuilder.New("test-ns", config.SandboxConfig{})))
	r.config.Engines.Default = command.Name
	r.config.Engines.Command = &cfg
	require.Error(t, r.ProcessTicket(t.Context(), ticketing.Ticket{ID: "42", RepoURL: "https://github.com/org/repo"}))
	jobs, err := k8s.BatchV1().Jobs("test-ns").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, jobs.Items)
}

func TestShadowDispatchChecksCredentialEnvironmentNames(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     map[string]string
		refused bool
	}{
		{name: "literal SCM credential", env: map[string]string{"GITLAB_TOKEN": "literal"}, refused: true},
		{name: "literal SCM origin", env: map[string]string{"GITLAB_URL": "https://gitlab.example.com"}},
		{name: "SCM URL with user info", env: map[string]string{"GITLAB_URL": "https://user@gitlab.example.com"}, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k8s := fake.NewSimpleClientset()
			cfg := command.Config{
				Image: "tool:v1", Command: []string{"tool", "apply"}, ShadowCommand: []string{"tool", "check"},
				Env: tc.env,
			}
			r := newShadowTestReconciler(newMockTicketing(nil), newShadowTestStore(t), k8s, WithEngine(command.New(cfg)))
			r.config.Engines.Default = command.Name
			r.config.Engines.Command = &cfg
			err := r.ProcessTicket(t.Context(), ticketing.Ticket{ID: "42", RepoURL: "https://gitlab.example.com/team/repo"})
			jobs, listErr := k8s.BatchV1().Jobs("test-ns").List(t.Context(), metav1.ListOptions{})
			require.NoError(t, listErr)
			if tc.refused {
				require.Error(t, err)
				assert.Empty(t, jobs.Items)
			} else {
				require.NoError(t, err)
				assert.Len(t, jobs.Items, 1)
			}
		})
	}
}

func TestCommandDispatchUsesShadowOnlySCMRefs(t *testing.T) {
	const (
		envName = "GITLAB_TOKEN"
		repoURL = "https://gitlab.example.com/team/repo"
	)
	for _, tt := range []struct {
		name    string
		ref     engine.SecretKeyRef
		sidecar bool
		shadow  bool
	}{
		{name: "shadow command uses the same key in a different Secret", ref: engine.SecretKeyRef{SecretName: "repo-reader", Key: "token"}, shadow: true},
		{name: "shadow per-repository sidecar uses a separate key", ref: engine.SecretKeyRef{PerRepository: true, Key: "token"}, sidecar: true, shadow: true},
		{name: "live command", ref: engine.SecretKeyRef{SecretName: "repo-reader", Key: "token"}},
		{name: "live per-repository sidecar", ref: engine.SecretKeyRef{PerRepository: true, Key: "token"}, sidecar: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k8s := fake.NewSimpleClientset()
			cfg := command.Config{
				Image: "tool:v1", Command: []string{"tool", "apply"}, ShadowCommand: []string{"tool", "check"},
			}
			refs := map[string]engine.SecretKeyRef{envName: tt.ref}
			if tt.sidecar {
				cfg.RepositorySecrets = map[string]string{repoURL: "repo-reader"}
				cfg.Sidecars = []engine.Sidecar{{Name: "reader", RunAsUser: 10001, ShadowSecretKeyRefs: refs}}
				if tt.shadow {
					cfg.SecretKeyRefs = map[string]engine.SecretKeyRef{"TOOL_TOKEN": {PerRepository: true, Key: "tool-token"}}
				}
			} else {
				cfg.ShadowSecretKeyRefs = refs
				if tt.shadow {
					cfg.SecretKeyRefs = map[string]engine.SecretKeyRef{"TOOL_TOKEN": {SecretName: "tool-auth", Key: "token"}}
				}
			}
			r := newShadowTestReconciler(newMockTicketing(nil), newShadowTestStore(t), k8s,
				WithEngine(command.New(cfg)), WithJobBuilder(jobbuilder.NewJobBuilder("test-ns")))
			defer r.stopEarly()
			r.config.Engines.Default = command.Name
			r.config.Engines.Command = &cfg
			r.config.Shadow = tt.shadow
			r.config.GuardRails.ApprovalGates = nil
			taskRepo := repoURL + ".git"
			if !tt.shadow {
				taskRepo = "https://gitlab.example.com/team/unmapped"
			}

			require.NoError(t, r.ProcessTicket(t.Context(), ticketing.Ticket{ID: "42", RepoURL: taskRepo}))
			jobs, err := k8s.BatchV1().Jobs("test-ns").List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			require.Len(t, jobs.Items, 1)
			pod := jobs.Items[0].Spec.Template.Spec
			container := pod.Containers[0]
			if tt.sidecar {
				require.Len(t, pod.InitContainers, 1)
				container = pod.InitContainers[0]
				assert.False(t, slices.ContainsFunc(pod.Containers[0].Env, func(env corev1.EnvVar) bool { return env.Name == envName }))
				if tt.shadow {
					assert.True(t, slices.ContainsFunc(pod.Containers[0].Env, func(env corev1.EnvVar) bool {
						return env.Name == "OSMIA_REPO_URL" && env.Value == repoURL
					}), "expected the canonical repository URL")
				}
			}
			index := slices.IndexFunc(container.Env, func(env corev1.EnvVar) bool { return env.Name == envName })
			if !tt.shadow {
				assert.Equal(t, -1, index)
				return
			}
			require.NotEqual(t, -1, index)
			require.NotNil(t, container.Env[index].ValueFrom)
			assert.Equal(t, &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "repo-reader"},
				Key:                  "token",
			}, container.Env[index].ValueFrom.SecretKeyRef)
		})
	}
}

func TestShadowCommandKeepsServiceAccountToken(t *testing.T) {
	k8s := fake.NewSimpleClientset()
	cfg := command.Config{
		Image: "tool:v1", Command: []string{"tool", "apply"}, ShadowCommand: []string{"tool", "check"},
		ServiceAccountToken: true,
	}
	r := newShadowTestReconciler(newMockTicketing(nil), newShadowTestStore(t), k8s,
		WithEngine(command.New(cfg)), WithJobBuilder(jobbuilder.NewJobBuilder("test-ns")))
	defer r.stopEarly()
	r.config.Engines.Default = command.Name
	r.config.Engines.Command = &cfg
	r.config.GuardRails.ApprovalGates = nil

	require.NoError(t, r.ProcessTicket(t.Context(), ticketing.Ticket{ID: "42", RepoURL: "https://gitlab.example.com/team/repo"}))
	jobs, err := k8s.BatchV1().Jobs("test-ns").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, jobs.Items, 1)
	pod := jobs.Items[0].Spec.Template.Spec
	require.NotNil(t, pod.AutomountServiceAccountToken)
	assert.False(t, *pod.AutomountServiceAccountToken)
	assert.True(t, slices.ContainsFunc(pod.Containers[0].VolumeMounts, func(mount corev1.VolumeMount) bool {
		return mount.MountPath == "/var/run/secrets/kubernetes.io/serviceaccount" && mount.ReadOnly
	}))
}

type shadowCredentialEngine struct {
	mockEngine
	config     engine.EngineConfig
	secretRefs map[string]engine.SecretKeyRef
}

func (e *shadowCredentialEngine) BuildExecutionSpec(task engine.Task, cfg engine.EngineConfig) (*engine.ExecutionSpec, error) {
	e.config = cfg
	spec, err := e.mockEngine.BuildExecutionSpec(task, cfg)
	if err != nil {
		return nil, err
	}
	spec.SecretKeyRefs = e.secretRefs
	return spec, nil
}

func TestShadowDispatchWithholdsControllerCredentials(t *testing.T) {
	store := newShadowTestStore(t)
	k8s := fake.NewSimpleClientset()
	eng := &shadowCredentialEngine{mockEngine: mockEngine{name: "codex"}}
	r := newShadowTestReconciler(newMockTicketing(nil), store, k8s, WithEngine(eng))
	r.config.SCM = config.SCMConfig{Backend: "github", Config: map[string]any{"token_secret": "scm-token"}}
	r.config.Notifications.Channels = []config.ChannelConfig{{Backend: "slack", Config: map[string]any{
		"token_secret": "slack-token", "channel_id": "channel",
	}}}
	require.NoError(t, r.ProcessTicket(t.Context(), ticketing.Ticket{
		ID: "42", Title: "Read logs", RepoURL: "https://github.com/org/repo",
	}))
	assert.Empty(t, eng.config.SecretKeyRefs)
	assert.Empty(t, eng.config.Env)
	jobs, err := k8s.BatchV1().Jobs("test-ns").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, jobs.Items, 1)
	require.NotNil(t, jobs.Items[0].Spec.Template.Spec.AutomountServiceAccountToken)
	assert.False(t, *jobs.Items[0].Spec.Template.Spec.AutomountServiceAccountToken)
}

func TestShadowDispatchRefusesUnauthorisedSecrets(t *testing.T) {
	for _, tt := range []struct {
		name, secret, configuredKey string
		envName                     string
		promptEngine                bool
		shadowRef                   bool
		emitLiveRef                 bool
	}{
		{name: "controller Secret", secret: "review-auth", configuredKey: "token"},
		{name: "callback signing Secret", secret: "callback-auth", configuredKey: "token"},
		{name: "ticketing Secret", secret: "ticketing-auth", configuredKey: "token"},
		{name: "Telegram notification Secret", secret: "telegram-auth", configuredKey: "token"},
		{name: "different command key", secret: "tool-auth", configuredKey: "other-key"},
		{name: "unconfigured command model reference", secret: "tool-auth"},
		{name: "prompt engine requests a non-model reference", secret: "tool-auth", envName: "REPO_CREDENTIAL", promptEngine: true},
		{name: "unconfigured SCM reference", secret: "repo-reader", envName: "GITLAB_TOKEN"},
		{name: "live SCM reference with a different shadow key", secret: "repo-reader", configuredKey: "other-key", envName: "GITLAB_TOKEN", shadowRef: true, emitLiveRef: true},
		{name: "configured plugin token reference", secret: "tool-auth", configuredKey: "token", envName: "OSMIA_PLUGIN_TOKEN_TEST"},
		{name: "configured askpass reference", secret: "repo-reader", configuredKey: "token", envName: "GIT_ASKPASS"},
		{name: "prompt engine requests an SCM reference", secret: "repo-reader", configuredKey: "token", envName: "GITLAB_TOKEN", promptEngine: true},
		{name: "shadow Slack reference", secret: "tool-auth", configuredKey: "token", envName: "SLACK_BOT_TOKEN", shadowRef: true},
		{name: "shadow plugin reference", secret: "tool-auth", configuredKey: "token", envName: "OSMIA_PLUGIN_TOKEN_TEST", shadowRef: true},
		{name: "shadow askpass reference", secret: "repo-reader", configuredKey: "token", envName: "GIT_ASKPASS", shadowRef: true},
		{name: "shadow SCM reference to controller Secret", secret: "review-auth", configuredKey: "token", envName: "GITLAB_TOKEN", shadowRef: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k8s := fake.NewSimpleClientset()
			cfg := command.Config{
				Image: "tool:v1", Command: []string{"tool", "apply"}, ShadowCommand: []string{"tool", "check"},
			}
			name := tt.envName
			if name == "" {
				name = "ANTHROPIC_API_KEY"
			}
			if tt.configuredKey != "" {
				cfg.SecretKeyRefs = map[string]engine.SecretKeyRef{name: {SecretName: tt.secret, Key: tt.configuredKey}}
			}
			if tt.shadowRef {
				cfg.ShadowSecretKeyRefs = cfg.SecretKeyRefs
				cfg.SecretKeyRefs = nil
			}
			engineCfg := cfg
			if !tt.shadowRef || tt.emitLiveRef {
				engineCfg.SecretKeyRefs = map[string]engine.SecretKeyRef{name: {SecretName: tt.secret, Key: "token"}}
			}
			var eng engine.ExecutionEngine = command.New(engineCfg)
			if tt.promptEngine {
				eng = &shadowCredentialEngine{
					mockEngine: mockEngine{name: "codex"},
					secretRefs: map[string]engine.SecretKeyRef{name: {SecretName: tt.secret, Key: "token"}},
				}
			}
			r := newShadowTestReconciler(newMockTicketing(nil), newShadowTestStore(t), k8s, WithEngine(eng))
			r.config.Engines.Default = eng.Name()
			r.config.Engines.Command = &cfg
			r.config.Callbacks.SigningSecret = "callback-auth"
			r.config.Review = config.ReviewConfig{Backend: "coderabbit", Config: map[string]any{"api_key_secret": "review-auth"}}
			r.config.Ticketing.Config = map[string]any{"token_secret": "ticketing-auth"}
			r.config.Notifications.Channels = []config.ChannelConfig{
				{Backend: "telegram", Config: map[string]any{"token_secret": "telegram-auth"}},
			}

			require.Error(t, r.ProcessTicket(t.Context(), ticketing.Ticket{ID: "42", RepoURL: "https://gitlab.com/team/repo"}))
			jobs, err := k8s.BatchV1().Jobs("test-ns").List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			require.Empty(t, jobs.Items)
		})
	}
}

func TestShadowTicketIdentityMatchesNativeIntakeAndSeparatesProviders(t *testing.T) {
	store := newShadowTestStore(t)
	k8s := fake.NewSimpleClientset()
	polled := ticketing.Ticket{ID: "42", Title: "Check logs", TicketType: "story", RepoURL: "https://github.com/org/repo", ExternalURL: "https://app.shortcut.com/team/story/42/old-title"}
	backend := &namedShadowTicketing{mockTicketing: newMockTicketing([]ticketing.Ticket{polled}), workspace: "team-id"}
	reconciler := newShadowTestReconciler(backend, store, k8s)
	require.True(t, reconciler.tick(t.Context(), false))

	require.NoError(t, reconciler.AdmitWebhookTicket(t.Context(), "shortcut", polled))
	runs, err := store.List(t.Context())
	require.NoError(t, err)
	require.Len(t, runs, 1)
	other := &namedShadowTicketing{mockTicketing: newMockTicketing(nil), workspace: "other-team-id"}
	otherReconciler := newShadowTestReconciler(other, store, k8s)
	require.True(t, otherReconciler.tick(t.Context(), false))
	require.NoError(t, otherReconciler.AdmitWebhookTicket(t.Context(), "shortcut", polled))
	require.NoError(t, reconciler.AdmitWebhookTicket(t.Context(), "generic", polled))

	runs, err = store.List(t.Context())
	require.NoError(t, err)
	assert.Len(t, runs, 3)
}

type namedShadowTicketing struct {
	*mockTicketing
	workspace string
}

func (b *namedShadowTicketing) WorkspaceID(context.Context) (string, error) {
	return b.workspace, nil
}

func (*namedShadowTicketing) Name() string { return "shortcut" }

func TestShadowRecoversJobWhenCreateResponseIsLost(t *testing.T) {
	store := newShadowTestStore(t)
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
	var requestMu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/member":
			_, _ = fmt.Fprint(w, `{"workspace2":{"id":"team-id"}}`)
			return
		case "/api/v3/stories/1":
			_, _ = fmt.Fprint(w, `{"id":1,"name":"First task","workflow_state_id":500,"description":"https://github.com/org/repo"}`)
			return
		}
		cursor := r.URL.Query().Get("cursor")
		requestMu.Lock()
		requests = append(requests, cursor)
		requestMu.Unlock()
		switch cursor {
		case "":
			_, _ = fmt.Fprintf(w, `{"data":[{"id":1,"workflow_state_id":500,"app_url":%q}],"next":"/api/v3/search/stories?cursor=second"}`, firstStory)
		case "second":
			_, _ = fmt.Fprint(w, `{"data":[{"id":2,"workflow_state_id":500,"name":"next task","app_url":"https://app.shortcut.com/team/story/2/next","description":"https://github.com/org/repo"}],"next":"/api/v3/search/stories?cursor=third"}`)
		default:
			t.Error("polled beyond the filled launch slot")
		}
	}))
	defer server.Close()
	backend := shortcut.NewShortcutBackend("test", 500, testLogger(), shortcut.WithBaseURL(server.URL+"/api/v3"))
	store := newShadowTestStore(t)
	k8s := fake.NewSimpleClientset()
	r := newShadowTestReconciler(backend, store, k8s)
	r.config.GuardRails.MaxConcurrentJobs = 1
	ticket, err := backend.ReadyTicket(t.Context(), 1)
	require.NoError(t, err)
	require.NotNil(t, ticket)
	r.jobsRecovered.Store(true)
	require.NoError(t, r.AdmitWebhookTicket(t.Context(), "shortcut", *ticket))
	require.NoError(t, r.AdmitWebhookTicket(t.Context(), "shortcut", *ticket))
	setShadowJobOutcome(t, k8s, batchv1.JobComplete, `{"success":true,"summary":"done"}`)
	require.True(t, r.tick(t.Context(), true))
	require.True(t, r.tick(t.Context(), true))

	requestMu.Lock()
	assert.Equal(t, []string{"", "second"}, requests)
	requestMu.Unlock()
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
	store := newShadowTestStore(t)
	k8s := fake.NewSimpleClientset()
	failing := &failShadowRunningSave{SQLiteStore: store}
	r := newShadowTestReconciler(newMockTicketing(nil), store, k8s, WithTaskRunStore(failing))

	require.Error(t, r.ProcessTicket(t.Context(), ticketing.Ticket{ID: "42", Title: "Read logs", RepoURL: "https://github.com/org/repo"}))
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
	store := newShadowTestStore(t)
	k8s := fake.NewSimpleClientset()
	backend := newMockTicketing(nil)
	r := newShadowTestReconciler(backend, store, k8s)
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
	assert.Empty(t, backend.markedProgress)
	assert.Empty(t, backend.markedComplete)
	assert.Empty(t, backend.markedFailed)
	assert.Empty(t, backend.comments)
}

func TestShadowStartupWaitsForUnconfirmedLiveCreate(t *testing.T) {
	ctx := t.Context()
	store := newShadowTestStore(t)
	client := fake.NewSimpleClientset()
	run := runningRun("unconfirmed-live", "live", "", time.Now())
	run.State = taskrun.StateQueued
	run.Claimed = true
	run.PendingJobName = "live-job"
	run.JobCreateDeadline = time.Now()
	require.NoError(t, store.Save(ctx, run))
	r := newShadowTestReconciler(newMockTicketing(nil), store, client)
	next := keyedStory("43", "", time.Now())

	require.False(t, r.recoverJobs(ctx))
	require.ErrorIs(t, r.AdmitWebhookTicket(ctx, "github", next), webhook.ErrTicketsNotReady)

	jobs := client.BatchV1().Jobs("test-ns")
	job := agentJob(run.PendingJobName)
	job.Namespace = "test-ns"
	_, err := jobs.Create(ctx, job, metav1.CreateOptions{})
	require.NoError(t, err)
	require.False(t, r.recoverJobs(ctx))
	setShadowJobOutcome(t, client, batchv1.JobComplete, "")
	assert.True(t, r.recoverJobs(ctx))
}
