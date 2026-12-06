package controller

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	restfake "k8s.io/client-go/rest/fake"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/tournament"
	"github.com/unitaryai/osmia/internal/watchdog"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
	"github.com/unitaryai/osmia/pkg/plugin/scm"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

const (
	commandSuccessLog = `{"type":"result","success":true,"summary":"checked","branch_name":"tool/check","merge_request_url":"https://gitlab.com/team/repo/-/merge_requests/42"}`
	ownedCommandPod   = `{"metadata":{"name":"tool-pod","uid":"tool-pod-uid","ownerReferences":[{"kind":"Job","name":"tool-job","uid":"tool-job-uid","controller":true}]},"status":{"phase":"Succeeded","containerStatuses":[{"name":"agent","state":{"terminated":{"startedAt":"2026-12-05T10:00:00Z"}}}]}}`
)

func TestCommandJobCompletion(t *testing.T) {
	const missingResult = "final result"
	const unknownPod = "terminal pod"
	tests := []struct {
		name        string
		log         string
		wantReason  string
		legacy      bool
		jobFailed   bool
		otherName   bool
		noReader    bool
		pods        string
		wantRetry   bool
		canFallback bool
	}{
		{name: "invalid result", log: `{"type":"result","success":true,"summary":null}`, wantReason: missingResult},
		{name: "command format under another engine name still requires the final line", log: commandSuccessLog + "\ncleanup diagnostic on stderr\n", wantReason: missingResult, otherName: true, canFallback: true},
		{name: "reported failure", log: `{"type":"result","success":false,"summary":"check failed"}`, wantReason: "check failed"},
		{name: "reported failure permits fallback", log: `{"type":"result","success":false,"summary":"check failed"}`, wantRetry: true},
		{name: "reported failure with non-zero exit", log: `{"type":"result","success":false,"summary":"check failed"}`, wantReason: "check failed", jobFailed: true},
		{name: "completed before the reader started", log: "diagnostic on stderr\n" + commandSuccessLog, noReader: true},
		{name: "replacement pod supersedes cached evicted pod result", log: commandSuccessLog, pods: strings.Replace(ownedCommandPod, "Succeeded", "Failed", 1) + "," + strings.ReplaceAll(ownedCommandPod, "tool-pod", "replacement-pod")},
		{name: "same job name with different owner cannot supply result", log: commandSuccessLog, noReader: true, pods: strings.ReplaceAll(ownedCommandPod, "tool-job-uid", "different-job-uid"), wantReason: unknownPod},
		{name: "two successful owned pods are ambiguous", log: commandSuccessLog, pods: ownedCommandPod + "," + strings.ReplaceAll(ownedCommandPod, "tool-pod", "replacement-pod"), wantReason: unknownPod, canFallback: true},
		{name: "crash-loop waiting status keeps the job failure", jobFailed: true, noReader: true, pods: strings.Replace(neverStartedCommandPod, "ImagePullBackOff", "CrashLoopBackOff", 1), wantReason: "job exited", canFallback: true},
		{name: "unknown termination keeps the job failure without fallback", jobFailed: true, noReader: true, pods: strings.Replace(neverStartedCommandPod, `"waiting":{"reason":"ImagePullBackOff"}`, `"terminated":{"reason":"ContainerStatusUnknown","exitCode":137}`, 1), wantReason: "job exited", canFallback: true, log: `{"type":"result","success":false,"summary":"unverified pod log"}`},
		{name: "pre-start deadline allows fallback", jobFailed: true, noReader: true, pods: neverStartedCommandPod, wantRetry: true},
		{name: "deadline before any pod exists allows fallback", jobFailed: true, noReader: true, pods: " ", wantRetry: true},
		{name: "started command with unknown result fails without fallback", jobFailed: true, noReader: true, canFallback: true, wantReason: missingResult},
		{name: "successful command in failed Job is never relaunched", jobFailed: true, log: commandSuccessLog, canFallback: true, wantReason: "job exited"},
		{name: "legacy engine without result", legacy: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			tb := newMockTicketing(nil)
			var eng engine.ExecutionEngine = commandEngine()
			if tt.legacy {
				eng = &mockEngine{name: "claude-code"}
			}
			if tt.otherName {
				eng = renamedCommandEngine{commandEngine()}
			}
			var created int
			client := restfake.CreateHTTPClient(func(req *http.Request) (*http.Response, error) {
				contentType, body := "application/json", ""
				switch req.URL.Path {
				case "/api/v1/namespaces/test-ns/pods":
					pods := tt.pods
					if pods == "" {
						pods = ownedCommandPod
						if tt.jobFailed {
							pods = strings.Replace(pods, "Succeeded", "Failed", 1)
						}
					}
					body = `{"kind":"PodList","apiVersion":"v1","items":[` + pods + `]}`
				case "/api/v1/namespaces/test-ns/pods/tool-pod/log":
					contentType, body = "text/plain", tt.log
					if strings.Contains(tt.pods, "replacement-pod") {
						body = `{"type":"result","success":true,"summary":"earlier pod"}`
					}
				case "/api/v1/namespaces/test-ns/pods/replacement-pod/log":
					contentType, body = "text/plain", commandSuccessLog
				case "/apis/batch/v1/namespaces/test-ns/jobs/tool-job":
					condition := "Complete"
					if tt.jobFailed {
						condition = "Failed"
					}
					body = fmt.Sprintf(`{"kind":"Job","apiVersion":"batch/v1","metadata":{"name":"tool-job","uid":"tool-job-uid"},"status":{"conditions":[{"type":%q,"status":"True","message":"job exited"}]}}`, condition)
				default:
					if (tt.wantRetry || tt.canFallback) && req.Method == http.MethodPost {
						created++
						return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{"Content-Type": {"application/json"}}, Body: req.Body}, nil
					}
					return nil, fmt.Errorf("unexpected Kubernetes request: %s %s", req.Method, req.URL.Path)
				}
				return commandAPIResponse(http.StatusOK, contentType, body), nil
			})
			k8s := kubernetes.NewForConfigOrDie(&rest.Config{Host: "https://kubernetes.example", Transport: client.Transport})
			r := NewReconciler(testConfig(), testLogger(), WithEngine(eng), WithTicketing(tb), WithK8sClient(k8s), WithNamespace("test-ns"),
				WithEngine(&mockEngine{name: "codex"}), WithJobBuilder(&mockJobBuilder{}))
			defer r.stopEarly()
			tr := taskrun.New("tr-1", "key-1", "TICKET-1", eng.Name())
			tr.CurrentEngine, tr.JobName, tr.MaxRetries = eng.Name(), "tool-job", 0
			require.NoError(t, tr.Transition(taskrun.StateRunning))
			tr.EngineAttempts = []string{eng.Name()}
			if tt.wantRetry || tt.canFallback {
				r.engineChains[tr.IdempotencyKey] = []string{eng.Name(), "codex"}
			}

			if !tt.noReader {
				r.startStreamReader(ctx, tr)
			}
			r.checkJobStatus(ctx, tr)

			if tt.wantRetry {
				assert.Equal(t, 1, created)
				assert.Equal(t, taskrun.StateRunning, tr.State)
				assert.Equal(t, "codex", tr.CurrentEngine)
				assert.Empty(t, tb.failReasons)
				return
			}
			if tt.wantReason != "" {
				assert.Zero(t, created)
				assert.Equal(t, taskrun.StateFailed, tr.State)
				require.Len(t, tb.failReasons, 1)
				assert.Contains(t, tb.failReasons[0], tt.wantReason)
				assert.Empty(t, tb.markedComplete)
				return
			}
			assert.Equal(t, taskrun.StateSucceeded, tr.State)
			assert.Equal(t, []string{"TICKET-1"}, tb.markedComplete)
			require.NotNil(t, tr.Result)
			if !tt.legacy {
				assert.Equal(t, "checked", tr.Result.Summary)
				assert.Equal(t, "tool/check", tr.Result.BranchName)
				assert.Equal(t, "https://gitlab.com/team/repo/-/merge_requests/42", tr.Result.MergeRequestURL)
			}
		})
	}
}

const neverStartedCommandPod = `{"metadata":{"name":"tool-pod","uid":"tool-pod-uid","ownerReferences":[{"kind":"Job","name":"tool-job","uid":"tool-job-uid","controller":true}]},"status":{"phase":"Failed","containerStatuses":[{"name":"agent","state":{"waiting":{"reason":"ImagePullBackOff"}}}]}}`

func TestCommandCompletionClaimsAttemptBeforeReadingLogs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reading, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var jobs atomic.Int32
	client := restfake.CreateHTTPClient(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodPost:
			jobs.Add(1)
			return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{"Content-Type": {"application/json"}}, Body: req.Body}, nil
		case strings.HasSuffix(req.URL.Path, "/jobs/tool-job"):
			return commandAPIResponse(http.StatusOK, "application/json", `{"kind":"Job","apiVersion":"batch/v1","metadata":{"name":"tool-job","uid":"tool-job-uid"},"status":{"conditions":[{"type":"Complete","status":"True"}]}}`), nil
		case strings.HasSuffix(req.URL.Path, "/pods"):
			return commandAPIResponse(http.StatusOK, "application/json", `{"kind":"PodList","apiVersion":"v1","items":[`+ownedCommandPod+`]}`), nil
		case strings.HasSuffix(req.URL.Path, "/tool-pod/log"):
			close(reading)
			<-release
			return commandAPIResponse(http.StatusOK, "text/plain", commandSuccessLog), nil
		default:
			return nil, fmt.Errorf("unexpected Kubernetes request: %s", req.URL.Path)
		}
	})
	k8s := kubernetes.NewForConfigOrDie(&rest.Config{Host: "https://kubernetes.example", Transport: client.Transport})
	wdConfig := watchdog.Config{MinConsecutiveTicks: 1}
	wdConfig.Rules.MaxCostPerJob = 1
	r := NewReconciler(testConfig(), testLogger(), WithEngine(commandEngine()), WithEngine(&mockEngine{name: "codex"}),
		WithK8sClient(k8s), WithNamespace("test-ns"), WithJobBuilder(&mockJobBuilder{}),
		WithTicketing(newMockTicketing(nil)), WithWatchdog(watchdog.New(wdConfig, testLogger())))
	defer r.stopEarly()
	tr := taskrun.New("tr-1", "key-1", "TICKET-1", "command")
	tr.CurrentEngine, tr.JobName, tr.CostUSD = "command", "tool-job", 2
	tr.EngineAttempts, r.engineChains[tr.IdempotencyKey] = []string{"command"}, []string{"command", "codex"}
	require.NoError(t, tr.Transition(taskrun.StateRunning))
	go func() {
		defer close(done)
		r.checkJobStatus(ctx, tr)
	}()
	select {
	case <-reading:
	case <-ctx.Done():
		t.Fatal("completion never reached the pod logs")
	}
	r.runWatchdogCheck(ctx, tr)
	close(release)
	<-done
	assert.Zero(t, jobs.Load(), "the watchdog must not replace the claimed Job")
	assert.Equal(t, "tool-job", tr.JobName)
	assert.Equal(t, taskrun.StateSucceeded, tr.State)
}

type renamedCommandEngine struct{ *command.Engine }

func (renamedCommandEngine) Name() string { return "other-command" }

func commandEngine() *command.Engine {
	return command.New(command.Config{Image: "tool:v1", Command: []string{"tool"}})
}

func TestCommandJobLaunchCollectsResult(t *testing.T) {
	tests := []struct {
		name          string
		fallback      bool
		followError   bool
		snapshotFails int32
		wantReads     int32
		wantFailure   bool
	}{
		{name: "fallback follows command pod logs", fallback: true},
		{name: "transport failure recovers from completed logs", followError: true, snapshotFails: 1, wantReads: 2},
		{name: "unreadable logs never launch a fallback or retry", followError: true, snapshotFails: 10, wantReads: 3, wantFailure: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			tb := newMockTicketing(nil)
			cfg := testConfig()
			cfg.Engines.Default, cfg.Engines.FallbackEngines = "command", []string{"codex"}
			if tt.fallback {
				cfg.Engines.Default, cfg.Engines.FallbackEngines = "codex", []string{"command"}
			}
			var jobs, follows, reads atomic.Int32
			client := restfake.CreateHTTPClient(func(req *http.Request) (*http.Response, error) {
				switch {
				case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/jobs"):
					jobs.Add(1)
					return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{"Content-Type": {"application/json"}}, Body: req.Body}, nil
				case strings.Contains(req.URL.Path, "/jobs/"):
					condition := "Complete"
					if tt.fallback && !strings.HasSuffix(req.URL.Path, "-fb2") {
						condition = "Failed"
					}
					return commandAPIResponse(http.StatusOK, "application/json", fmt.Sprintf(`{"kind":"Job","apiVersion":"batch/v1","metadata":{"name":%q,"uid":"tool-job-uid"},"status":{"conditions":[{"type":%q,"status":"True","message":"job exited"}]}}`, path.Base(req.URL.Path), condition)), nil
				case strings.HasSuffix(req.URL.Path, "/pods"):
					return commandAPIResponse(http.StatusOK, "application/json", `{"kind":"PodList","apiVersion":"v1","items":[`+ownedCommandPod+`]}`), nil
				case strings.HasSuffix(req.URL.Path, "/tool-pod/log"):
					if req.URL.Query().Get("follow") == "true" {
						follows.Add(1)
						if !tt.followError {
							return commandAPIResponse(http.StatusOK, "text/plain", commandSuccessLog), nil
						}
					} else if reads.Add(1) > tt.snapshotFails {
						return commandAPIResponse(http.StatusOK, "text/plain", commandSuccessLog), nil
					}
					return commandAPIResponse(http.StatusInternalServerError, "text/plain", "log unavailable"), nil
				default:
					return nil, fmt.Errorf("unexpected Kubernetes request: %s %s", req.Method, req.URL.Path)
				}
			})
			k8s := kubernetes.NewForConfigOrDie(&rest.Config{Host: "https://kubernetes.example", Transport: client.Transport})
			r := NewReconciler(cfg, testLogger(), WithEngine(commandEngine()), WithEngine(&mockEngine{name: "codex"}),
				WithTicketing(tb), WithJobBuilder(&mockJobBuilder{}), WithK8sClient(k8s), WithNamespace("test-ns"))
			defer r.stopEarly()
			require.NoError(t, r.ProcessTicket(ctx, ticketing.Ticket{ID: "TICKET-1", Title: "Run the tool", RepoURL: "https://gitlab.com/team/repo"}))
			tr := r.taskRuns["TICKET-1-1"]
			require.NotNil(t, tr)
			r.checkJobStatus(ctx, tr)
			if tt.fallback {
				require.Equal(t, "command", tr.CurrentEngine)
				r.checkJobStatus(ctx, tr)
				assert.Equal(t, int32(2), jobs.Load())
			} else {
				assert.Equal(t, int32(1), jobs.Load())
			}

			assert.Equal(t, int32(1), follows.Load())
			assert.Equal(t, tt.wantReads, reads.Load())
			if tt.wantFailure {
				assert.Equal(t, taskrun.StateFailed, tr.State)
				assert.Equal(t, []string{tr.TicketID}, tb.markedFailed)
				assert.Empty(t, tb.markedComplete)
				return
			}
			assert.Equal(t, taskrun.StateSucceeded, tr.State)
			assert.Equal(t, []string{"TICKET-1"}, tb.markedComplete)
			require.NotNil(t, tr.Result)
			assert.Equal(t, "checked", tr.Result.Summary)
			saved, err := r.taskRunStore.Get(ctx, tr.ID)
			require.NoError(t, err)
			assert.Equal(t, command.Name, saved.ResultEngine)
			assert.Equal(t, "tool/check", saved.Result.BranchName)
		})
	}
}

func commandAPIResponse(status int, contentType, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {contentType}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestReviewFollowUpUsesOriginatingCommand(t *testing.T) {
	const (
		repoURL = "https://gitlab.com/team/repo"
		mrURL   = repoURL + "/-/merge_requests/42"
		branch  = "scm/review-branch"
		body    = "Please fix the error handling.\nInclude the original error."
	)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	k8s := fake.NewSimpleClientset()
	store, err := taskrun.NewSQLiteStore(ctx, ":memory:", testLogger())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	origin := taskrun.New("origin", "origin-key", "TICKET-1", "codex")
	origin.CurrentEngine = "codex"
	origin.ResultEngine = command.Name
	origin.MergeRequestEngines = map[string]string{mrURL: command.Name}
	origin.EngineAttempts = []string{command.Name, "codex"}
	origin.RepoURL = "git@gitlab.com:team/repo.git"
	origin.Result = &engine.TaskResult{Success: true, MergeRequestURL: mrURL, BranchName: branch}
	require.NoError(t, origin.Transition(taskrun.StateRunning))
	require.NoError(t, origin.Transition(taskrun.StateSucceeded))
	require.NoError(t, store.Save(ctx, origin))

	backend := commandReviewSCM{status: scm.PullRequest{State: "open", BranchName: branch, SourceRepoURL: repoURL, HeadSHA: "0123456789012345678901234567890123456789"}, comments: []scm.ReviewComment{{
		ID: "comment-1", Author: "review-bot", FilePath: "main.go", Line: 3, Body: body, Created: time.Now(),
	}}}
	poller := reviewpoller.New(config.ReviewResponseConfig{}, reviewpoller.NewRuleBasedClassifier(nil), testLogger()).WithSCMBackend(&backend)
	cfg := testConfig()
	cfg.Engines.Default = "codex"
	r := NewReconciler(cfg, testLogger(), WithEngine(commandEngine()), WithEngine(&mockEngine{name: "codex"}),
		WithJobBuilder(jobbuilder.NewJobBuilder("test-ns")), WithK8sClient(k8s), WithNamespace("test-ns"),
		WithTaskRunStore(store), WithTicketing(newMockTicketing(nil)), WithReviewPoller(poller), WithSCMBackend(&backend))
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx, time.Millisecond) }()
	t.Cleanup(func() {
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	})

	require.Eventually(t, func() bool { return poller.IsTracked(mrURL) }, time.Second, 5*time.Millisecond)
	poller.PollOnce(ctx)
	require.Eventually(t, func() bool {
		jobs, err := k8s.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{})
		return err == nil && len(jobs.Items) == 1
	}, time.Second, 5*time.Millisecond)
	jobs, err := k8s.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	pod := jobs.Items[0].Spec.Template
	require.Len(t, pod.Spec.Containers, 1)
	agent := pod.Spec.Containers[0]
	require.Equal(t, []string{"tool"}, agent.Command)
	env := make(map[string]string)
	for _, v := range agent.Env {
		env[v.Name] = v.Value
	}
	// Check values without printing the container environment.
	require.True(t, env["OSMIA_REPO_URL"] == repoURL, "follow-up must use the SCM-reported repository URL")
	require.True(t, env["OSMIA_BRANCH"] == branch, "follow-up must receive the reported branch")
	require.True(t, env["OSMIA_HEAD_SHA"] == backend.status.HeadSHA, "follow-up must receive the current SCM head")
	require.True(t, env["OSMIA_PRIOR_MR_URL"] == mrURL, "follow-up must receive the original MR URL")
	require.True(t, env["OSMIA_FOLLOW_UP"] == "true", "follow-up flag must be set")
	path := env["OSMIA_REVIEW_COMMENTS_PATH"]
	require.True(t, path != "", "review comments path must be set")
	require.Len(t, agent.VolumeMounts, 1)
	mount := agent.VolumeMounts[0]
	assert.True(t, mount.MountPath == path && mount.ReadOnly, "comments path must be mounted read-only")
	require.Len(t, pod.Spec.Volumes, 1)
	volume := pod.Spec.Volumes[0]
	require.Equal(t, mount.Name, volume.Name)
	require.NotNil(t, volume.DownwardAPI)
	require.Len(t, volume.DownwardAPI.Items, 1)
	item := volume.DownwardAPI.Items[0]
	require.Equal(t, mount.SubPath, item.Path)
	key := strings.TrimSuffix(strings.TrimPrefix(item.FieldRef.FieldPath, "metadata.annotations['"), "']")
	assert.Equal(t, body, pod.Annotations[key])
}

type commandReviewSCM struct {
	scm.Backend
	comments []scm.ReviewComment
	status   scm.PullRequest
	replies  []string
	notes    []string
	pipeline *scm.Pipeline
	onReply  func()
}

func (b commandReviewSCM) ListReviewComments(context.Context, string) ([]scm.ReviewComment, error) {
	return b.comments, nil
}

func (b commandReviewSCM) GetPullRequestStatus(context.Context, string) (*scm.PullRequest, error) {
	return &b.status, nil
}

func (b *commandReviewSCM) ReplyToComment(_ context.Context, _, commentID, _, body string) error {
	if commentID == "" {
		b.notes = append(b.notes, body)
		return nil
	}
	b.replies = append(b.replies, commentID)
	if b.onReply != nil {
		b.onReply()
	}
	return nil
}

func (b *commandReviewSCM) LatestPipeline(context.Context, string) (*scm.Pipeline, error) {
	return b.pipeline, nil
}

func TestTournamentJudgeRefusesCommand(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig()
	cfg.CompetitiveExecution = config.CompetitiveExecutionConfig{Enabled: true, DefaultCandidates: 2, JudgeEngine: "command"}
	cfg.Engines.Default, cfg.Engines.FallbackEngines = "codex", []string{"aider"}
	k8s := fake.NewSimpleClientset()
	store := taskrun.NewMemoryStore()
	r := NewReconciler(cfg, testLogger(), WithEngine(commandEngine()), WithEngine(&mockEngine{name: "aider"}),
		WithEngine(&mockEngine{name: "codex"}), WithJobBuilder(&mockJobBuilder{}), WithK8sClient(k8s), WithNamespace("test-ns"),
		WithTicketing(newMockTicketing(nil)), WithTaskRunStore(store), WithTournamentCoordinator(tournament.NewCoordinator(testLogger())))
	defer r.stopEarly()

	ticket := ticketing.Ticket{ID: "TICKET-1", Title: "Compare fixes", RepoURL: "https://gitlab.com/team/repo"}
	require.Error(t, r.launchTournament(ctx, ticket))
	assert.Empty(t, k8s.Actions())
}
