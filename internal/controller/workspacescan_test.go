package controller

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/workspacescan"
	"github.com/unitaryai/osmia/pkg/engine"
)

func TestWithReadOnlyWorkspaceMovesTheSCMTokenToTheCheckout(t *testing.T) {
	r := NewReconciler(testConfig(), testLogger())
	cfg := engine.EngineConfig{SecretKeyRefs: map[string]engine.SecretKeyRef{
		"ANTHROPIC_API_KEY": {SecretName: "agent", Key: "anthropic"},
		"GITLAB_TOKEN":      {SecretName: "scm", Key: "gitlab"},
	}}
	task := engine.Task{
		RepoURL:       "https://gitlab.example.com/acme/app.git",
		CheckoutRef:   "0123456789abcdef0123456789abcdef01234567",
		ExecutionMode: engine.ModeReadOnly,
	}

	got, ws, err := r.withReadOnlyWorkspace(task, cfg)

	require.NoError(t, err)
	assert.Equal(t, map[string]engine.SecretKeyRef{
		"ANTHROPIC_API_KEY": {SecretName: "agent", Key: "anthropic"},
	}, got.SecretKeyRefs, "the agent no longer gets the SCM token")
	assert.Contains(t, cfg.SecretKeyRefs, "GITLAB_TOKEN", "the caller's config is not changed")
	assert.Equal(t, &engine.ReadOnlyWorkspace{
		RepoURL:   task.RepoURL,
		Ref:       task.CheckoutRef,
		Image:     config.DefaultWorkspaceScanImage,
		Token:     &engine.SecretKeyRef{SecretName: "scm", Key: "gitlab"},
		TokenHost: "gitlab.example.com",
		Username:  "oauth2",
	}, ws)
}

func TestWithReadOnlyWorkspace(t *testing.T) {
	tests := []struct {
		name          string
		mode          engine.ExecutionMode
		repoURL       string
		wantWorkspace bool
		wantErr       string
	}{
		{name: "a read-write task gets none", mode: engine.ModeClonePushMR, repoURL: "https://github.com/acme/app", wantWorkspace: false},
		{name: "a task with no mode gets none", mode: "", repoURL: "https://github.com/acme/app", wantWorkspace: false},
		{name: "a read_only task gets one", mode: engine.ModeReadOnly, repoURL: "https://github.com/acme/app", wantWorkspace: true},
		{name: "a token needs a repository host", mode: engine.ModeReadOnly, repoURL: "git@github.com:acme/app.git", wantErr: "has no host"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewReconciler(testConfig(), testLogger())
			cfg := engine.EngineConfig{SecretKeyRefs: map[string]engine.SecretKeyRef{"GITHUB_TOKEN": {SecretName: "scm", Key: "github"}}}

			got, ws, err := r.withReadOnlyWorkspace(engine.Task{RepoURL: tt.repoURL, ExecutionMode: tt.mode}, cfg)

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantWorkspace, ws != nil)
			assert.Equal(t, !tt.wantWorkspace, len(got.SecretKeyRefs) == 1, "only a read_only task loses the token")
		})
	}
}

const scanJobUID = types.UID("job-uid")

// scanJob is a read_only run's Job as Kubernetes reports it once it has ended.
func scanJob() *batchv1.Job {
	return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "job-tr-1", Namespace: "test-ns", UID: scanJobUID}}
}

// scanPod returns a pod of the Job owned by owner whose scan container
// ended with state, or never ended when state is nil.
func scanPod(name string, owner types.UID, state *corev1.ContainerStateTerminated) *corev1.Pod {
	controller := true
	status := corev1.ContainerStatus{Name: workspacescan.ContainerName}
	if state != nil {
		status.State.Terminated = state
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       "test-ns",
			Labels:          map[string]string{batchv1.JobNameLabel: "job-tr-1"},
			OwnerReferences: []metav1.OwnerReference{{Kind: "Job", Name: "job-tr-1", UID: owner, Controller: &controller}},
		},
		Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{status}},
	}
}

func terminated(exitCode int32, message string, finished time.Time) *corev1.ContainerStateTerminated {
	return &corev1.ContainerStateTerminated{ExitCode: exitCode, Message: message, FinishedAt: metav1.NewTime(finished)}
}

func TestReadWorkspaceScan(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	withheld := `{"kind":"withheld","path":"/context/a/.env","rule":"osmia-secret-file"}` + "\n" +
		`{"kind":"summary","withheld":1,"flagged":0}` + "\n"
	clean := `{"kind":"summary","withheld":0,"flagged":0}` + "\n"
	tests := []struct {
		name         string
		pods         []*corev1.Pod
		wantWithheld int
		wantErr      string
	}{
		{
			name:         "reads the report",
			pods:         []*corev1.Pod{scanPod("p1", scanJobUID, terminated(0, withheld, now))},
			wantWithheld: 1,
		},
		{
			name: "reads the latest attempt's report",
			pods: []*corev1.Pod{
				scanPod("p1", scanJobUID, terminated(0, withheld, now)),
				scanPod("p2", scanJobUID, terminated(0, clean, now.Add(time.Minute))),
			},
			wantWithheld: 0,
		},
		{
			name:    "ignores a pod of another Job with the same name",
			pods:    []*corev1.Pod{scanPod("p1", "other-uid", terminated(0, clean, now))},
			wantErr: "the scan did not finish",
		},
		{
			name:    "no pods",
			wantErr: "the scan did not finish",
		},
		{
			name:    "the scan never ended",
			pods:    []*corev1.Pod{scanPod("p1", scanJobUID, nil)},
			wantErr: "the scan did not finish",
		},
		{
			name:    "the scan failed",
			pods:    []*corev1.Pod{scanPod("p1", scanJobUID, terminated(2, clean, now))},
			wantErr: "exit code 2",
		},
		{
			name:    "the report was cut short",
			pods:    []*corev1.Pod{scanPod("p1", scanJobUID, terminated(0, `{"kind":"withheld","path":"/a","rule":"r"}`, now))},
			wantErr: "malformed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k8s := fake.NewSimpleClientset()
			for _, pod := range tt.pods {
				_, err := k8s.CoreV1().Pods("test-ns").Create(context.Background(), pod, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			r := NewReconciler(testConfig(), testLogger(), WithK8sClient(k8s), WithNamespace("test-ns"))

			report := r.readWorkspaceScan(context.Background(), scanJob())

			if tt.wantErr != "" {
				assert.Contains(t, report.Error, tt.wantErr)
				assert.False(t, report.Complete(), "a report that cannot be read makes the review incomplete")
				assert.True(t, report.ApprovalBlocked())
				return
			}
			assert.Empty(t, report.Error)
			assert.Equal(t, tt.wantWithheld, report.WithheldCount)
		})
	}
}

// TestReadOnlyRunCallsBackWithTheWorkspaceScan drives a read_only run whose
// scan withheld a secret file and flagged a line to its end, and checks its
// callback says the review is incomplete and must not be approved by an AI,
// naming the file but not its content.
func TestReadOnlyRunCallsBackWithTheWorkspaceScan(t *testing.T) {
	rcv := newCallbackReceiver(t, http.StatusNoContent)
	tr := runningCallbackRun(rcv.url())
	tr.ExecutionMode = engine.ModeReadOnly
	job := finishedJob(batchv1.JobComplete, "", "")
	job.UID = scanJobUID
	report := `{"kind":"withheld","path":"/context/git.example.com/acme/lib/.env","rule":"osmia-secret-file"}` + "\n" +
		`{"kind":"flagged","path":"/context/git.example.com/acme/lib/README.md","line":2,"rule":"osmia-injection-override"}` + "\n" +
		`{"kind":"summary","withheld":1,"flagged":1}` + "\n"
	r := callbackReconciler(tr, job, WithCallbackHandler(testCallbackHandler(callbackSecret)))
	_, err := r.k8sClient.CoreV1().Pods("test-ns").Create(context.Background(),
		scanPod("p1", scanJobUID, terminated(0, report, time.Now())), metav1.CreateOptions{})
	require.NoError(t, err)

	tickAndWait(r)

	got := rcv.onlyCallback().payload.WorkspaceScan
	require.NotNil(t, got)
	assert.False(t, got.Complete)
	assert.True(t, got.ApprovalBlocked)
	assert.Equal(t, []workspacescan.WithheldFile{{Path: "/context/git.example.com/acme/lib/.env", Rule: "osmia-secret-file"}}, got.WithheldFiles)
	assert.Equal(t, 1, got.FlaggedCount)
	require.NotNil(t, tr.WorkspaceScan, "recorded on the run")
}

func TestReviewTaskBaseRefReachesTheCheckoutAndIsKeptOnTheRun(t *testing.T) {
	const base = "89abcdef0123456789abcdef0123456789abcdef"
	jobs := &recordingJobBuilder{}
	h := newReviewHarness(t, reviewTestConfig(), WithJobBuilder(jobs))
	fields := h.validReviewFields()
	fields["base_ref"] = base

	tr := h.accepted(h.submit(fields))

	require.Len(t, jobs.specs, 1)
	require.NotNil(t, jobs.specs[0].Workspace)
	assert.Equal(t, base, jobs.specs[0].Workspace.BaseRef)
	assert.Equal(t, base, tr.BaseRef, "recorded on the run, so a retry writes the same diff")
	assert.Equal(t, base, h.r.taskForRun(tr).BaseRef)
}
