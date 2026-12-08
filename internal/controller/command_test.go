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
	batchv1 "k8s.io/api/batch/v1"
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
	commandMRURL      = "https://gitlab.com/team/repo/-/merge_requests/42"
	commandSummary    = "driver fix (abcdef123456)"
	commandSuccessLog = `{"type":"result","success":true,"summary":"` + commandSummary + `\n\n` + commandMRURL + `","branch_name":"tool/check","merge_request_url":"` + commandMRURL + `"}`
	ownedCommandPod   = `{"metadata":{"name":"tool-pod","uid":"tool-pod-uid","ownerReferences":[{"kind":"Job","name":"tool-job","uid":"tool-job-uid","controller":true}]},"status":{"phase":"Succeeded","containerStatuses":[{"name":"agent","state":{"terminated":{"startedAt":"2026-12-05T10:00:00Z"}}}]}}`
)

func TestCommandJobCompletion(t *testing.T) {
	const reportedFailure = `{"type": "result", "success": false, "summary": "admission_refused"}`
	const waiting = `"waiting":{"reason":"ImagePullBackOff"}`
	tests := []struct {
		name, log, pods, followPods, wantReason                                          string
		legacy, jobFailed, deadline, follow, renamed, wantRetry, wantFailure, noFallback bool
	}{
		{name: "no result", wantFailure: true},
		{name: "null summary", log: `{"type":"result","success":true,"summary":null}`, wantFailure: true},
		{name: "trailing diagnostic", log: commandSuccessLog + "\ncleanup diagnostic\n", follow: true, renamed: true, wantFailure: true},
		{name: "reported failure preserves the tool summary", log: reportedFailure, wantFailure: true, noFallback: true, wantReason: "admission_refused"},
		{name: "reported failure permits fallback", log: reportedFailure, wantRetry: true},
		{name: "failed Job cannot succeed on a valid result", jobFailed: true, deadline: true, log: commandSuccessLog, wantFailure: true, wantReason: "job exited"},
		{name: "replacement pod supersedes cached result", log: commandSuccessLog, follow: true, pods: strings.Replace(ownedCommandPod, "Succeeded", "Failed", 1) + "," + strings.ReplaceAll(ownedCommandPod, "tool-pod", "replacement-pod")},
		{name: "another Job cannot supply result", log: commandSuccessLog, pods: strings.ReplaceAll(ownedCommandPod, "tool-job-uid", "different-job-uid"), wantFailure: true},
		{name: "multiple successful pods make outcome unknown", log: commandSuccessLog, pods: ownedCommandPod + "," + strings.ReplaceAll(ownedCommandPod, "tool-pod", "replacement-pod"), wantFailure: true},
		{name: "unknown termination blocks fallback", jobFailed: true, pods: strings.Replace(neverStartedCommandPod, `"waiting":{"reason":"ImagePullBackOff"}`, `"terminated":{"reason":"ContainerStatusUnknown","exitCode":137}`, 1), log: reportedFailure, wantFailure: true, wantReason: "job exited"},
		{name: "pre-start deadline permits fallback", jobFailed: true, pods: neverStartedCommandPod, wantRetry: true},
		{name: "container cannot run permits fallback after follow fails", jobFailed: true, followPods: strings.Replace(neverStartedCommandPod, waiting, `"terminated":{"reason":"ContainerCannotRun"}`, 1), wantRetry: true},
		{name: "start error permits fallback after follow fails", jobFailed: true, followPods: strings.Replace(neverStartedCommandPod, waiting, `"terminated":{"reason":"StartError"}`, 1), wantRetry: true},
		{name: "missing previously started pod blocks fallback", jobFailed: true, followPods: ownedCommandPod, pods: " ", wantFailure: true, wantReason: "job exited"},
		{name: "legacy engine can succeed without a result", legacy: true},
		{name: "reported failure with non-zero exit", log: `{"type":"result","success":false,"summary":"check failed"}`, wantFailure: true, wantReason: "check failed", jobFailed: true, noFallback: true},
		{name: "completed before the reader started", log: "diagnostic on stderr\n" + commandSuccessLog},
		{name: "crash-loop waiting status keeps the job failure", jobFailed: true, pods: strings.Replace(neverStartedCommandPod, "ImagePullBackOff", "CrashLoopBackOff", 1), wantFailure: true},
		{name: "started command with unknown result fails without fallback", jobFailed: true, wantFailure: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			tb := newMockTicketing(nil)
			var eng engine.ExecutionEngine = commandEngine()
			if tt.legacy {
				eng = &mockEngine{name: "claude-code"}
			}
			if tt.renamed {
				eng = renamedCommandEngine{commandEngine()}
			}
			var created int
			client := restfake.CreateHTTPClient(func(req *http.Request) (*http.Response, error) {
				contentType, body := "application/json", ""
				switch req.URL.Path {
				case "/api/v1/namespaces/test-ns/pods":
					pods := tt.pods
					if tt.followPods != "" && (pods == "" || strings.HasPrefix(req.URL.Query().Get("labelSelector"), batchv1.JobNameLabel+"=")) {
						pods = tt.followPods
					}
					if pods == "" {
						pods = ownedCommandPod
						if tt.jobFailed {
							pods = strings.Replace(pods, "Succeeded", "Failed", 1)
						}
					}
					body = `{"kind":"PodList","apiVersion":"v1","items":[` + pods + `]}`
				case "/api/v1/namespaces/test-ns/pods/tool-pod/log":
					if tt.followPods != "" {
						return commandAPIResponse(http.StatusBadRequest, "text/plain", "log unavailable"), nil
					}
					contentType, body = "text/plain", tt.log
					if strings.Contains(tt.pods, "replacement-pod") {
						body = `{"type":"result","success":true,"summary":"earlier pod"}`
					}
				case "/api/v1/namespaces/test-ns/pods/replacement-pod/log":
					contentType, body = "text/plain", commandSuccessLog
				case "/apis/batch/v1/namespaces/test-ns/jobs/tool-job":
					condition, reason := "Complete", ""
					if tt.jobFailed {
						condition = "Failed"
					}
					if tt.deadline {
						reason = "DeadlineExceeded"
					}
					body = fmt.Sprintf(`{"kind":"Job","apiVersion":"batch/v1","metadata":{"name":"tool-job","uid":"tool-job-uid"},"status":{"conditions":[{"type":%q,"status":"True","reason":%q,"message":"job exited"}]}}`, condition, reason)
				default:
					if req.Method == http.MethodPost {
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
			if !tt.noFallback {
				r.engineChains[tr.IdempotencyKey] = []string{eng.Name(), "codex"}
			}

			if tt.follow || tt.followPods != "" {
				r.startStreamReader(ctx, tr)
			}
			if tt.followPods != "" {
				r.drainStreamReader(ctx, tr.ID)
			}
			r.checkJobStatus(ctx, tr)

			if tt.wantRetry {
				assert.Equal(t, 1, created)
				assert.Equal(t, taskrun.StateRunning, tr.State)
				assert.Equal(t, "codex", tr.CurrentEngine)
				assert.Empty(t, tb.failReasons)
				return
			}
			if tt.wantFailure {
				assert.Zero(t, created)
				assert.Equal(t, taskrun.StateFailed, tr.State)
				assert.Equal(t, tt.deadline, tr.DeadlineExceeded)
				assert.Equal(t, []string{tr.TicketID}, tb.markedFailed)
				require.Len(t, tb.failReasons, 1)
				if tt.wantReason != "" {
					assert.Contains(t, tb.failReasons[0], tt.wantReason)
					assert.Contains(t, tr.FailureReason, tt.wantReason)
				}
				assert.Empty(t, tb.markedComplete)
				return
			}
			assert.Equal(t, taskrun.StateSucceeded, tr.State)
			assert.Equal(t, []string{"TICKET-1"}, tb.markedComplete)
			if !tt.legacy {
				require.NotNil(t, tr.Result)
				assert.Equal(t, commandSummary+"\n\n"+commandMRURL, tr.Result.Summary)
				assert.Equal(t, "tool/check", tr.Result.BranchName)
				assert.Equal(t, commandMRURL, tr.Result.MergeRequestURL)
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
	const costLog = "{\"type\":\"cost\",\"input_tokens\":10,\"output_tokens\":5,\"cost_usd\":0.01}\n" +
		"{\"type\":\"cost\",\"input_tokens\":20,\"output_tokens\":7,\"cost_usd\":0.02}\n"
	tests := []struct {
		name          string
		fallback      bool
		followError   bool
		snapshotFails int32
		wantFailure   bool
		costLog       string
	}{
		{name: "fallback follows command pod logs", fallback: true, snapshotFails: 10},
		{name: "transport failure recovers result and latest cost from completed logs", followError: true, snapshotFails: 1, costLog: costLog},
		{name: "completed logs without cost record zero usage", followError: true},
		{name: "unreadable logs never launch a fallback or retry", followError: true, snapshotFails: 10, wantFailure: true},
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
			var jobs, reads, follows atomic.Int32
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
						return commandAPIResponse(http.StatusOK, "text/plain", tt.costLog+commandSuccessLog), nil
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
			if tt.wantFailure {
				assert.Equal(t, taskrun.StateFailed, tr.State)
				assert.Equal(t, []string{tr.TicketID}, tb.markedFailed)
				assert.Empty(t, tb.markedComplete)
				return
			}
			assert.Equal(t, taskrun.StateSucceeded, tr.State)
			assert.Equal(t, []string{"TICKET-1"}, tb.markedComplete)
			require.NotNil(t, tr.Result)
			assert.Equal(t, commandSummary+"\n\n"+commandMRURL, tr.Result.Summary)
			saved, err := r.taskRunStore.Get(ctx, tr.ID)
			require.NoError(t, err)
			assert.Equal(t, command.Name, saved.ResultEngine)
			assert.Equal(t, "tool/check", saved.Result.BranchName)
			if tt.costLog != "" {
				assert.Equal(t, 0.02, tr.Result.CostEstimateUSD)
				assert.Equal(t, &engine.TokenUsage{InputTokens: 20, OutputTokens: 7}, tr.Result.TokenUsage)
			} else {
				assert.Zero(t, tr.Result.CostEstimateUSD)
				assert.Equal(t, &engine.TokenUsage{}, tr.Result.TokenUsage)
			}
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

func TestReviewFollowUpUsesEligibleFallback(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig()
	cfg.Engines.Default = command.Name
	cfg.Engines.FallbackEngines = []string{"codex", command.Name}

	const branch = "feature/widget"
	origin := succeeded("origin", reviewTestMR, time.Now().Add(-time.Minute))
	origin.Engine, origin.CurrentEngine, origin.ResultEngine = command.Name, "codex", "codex"
	origin.EngineAttempts = []string{command.Name, "codex"}
	origin.MergeRequestEngines = map[string]string{reviewTestMR: "codex"}
	origin.RepoURL, origin.Result.BranchName = reviewTestRepo, branch
	store := taskrun.NewMemoryStore()
	require.NoError(t, store.Save(ctx, origin))

	backend := &commandReviewSCM{
		status: scm.PullRequest{State: "open", BranchName: branch, SourceRepoURL: reviewTestRepo},
		comments: []scm.ReviewComment{
			{ID: "1", Author: "reviewer", Body: "Please fix the error handling.", Created: time.Now()},
		},
	}
	poller := reviewpoller.New(cfg.ReviewResponse, reviewpoller.NewRuleBasedClassifier(nil), testLogger()).WithSCMBackend(backend)
	r := NewReconciler(cfg, testLogger(), WithEngine(commandEngine()), WithEngine(&mockEngine{name: "codex"}),
		WithTaskRunStore(store), WithJobBuilder(&mockJobBuilder{}), WithK8sClient(fake.NewSimpleClientset()),
		WithNamespace("test-ns"), WithReviewPoller(poller), WithSCMBackend(backend))
	defer r.stopEarly()

	r.restoreReviewTracking(ctx)
	poller.PollOnce(ctx)
	requests := poller.DrainFollowUps()
	require.Len(t, requests, 1)
	require.True(t, r.processFollowUpTask(ctx, requests[0]))

	runs, err := store.List(ctx)
	require.NoError(t, err)
	require.Len(t, runs, 2)
	followUp := runs[0]
	if followUp.ID == origin.ID {
		followUp = runs[1]
	}
	assert.Equal(t, []string{"codex"}, followUp.EngineChain)
	assert.Equal(t, "codex", followUp.CurrentEngine)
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
	cfg := testConfig()
	cfg.CompetitiveExecution = config.CompetitiveExecutionConfig{Enabled: true, DefaultCandidates: 2, JudgeEngine: command.Name}
	k8s := fake.NewSimpleClientset()
	r := NewReconciler(cfg, testLogger(), WithEngine(commandEngine()), WithEngine(&mockEngine{name: cfg.Engines.Default}),
		WithJobBuilder(&mockJobBuilder{}), WithK8sClient(k8s), WithTicketing(newMockTicketing(nil)),
		WithTournamentCoordinator(tournament.NewCoordinator(testLogger())))
	defer r.stopEarly()

	ticket := ticketing.Ticket{ID: "TICKET-1", Title: "Compare fixes", RepoURL: "https://gitlab.com/team/repo"}
	require.Error(t, r.ProcessTicket(context.Background(), ticket))
	assert.Empty(t, k8s.Actions())
}
