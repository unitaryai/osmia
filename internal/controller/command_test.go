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
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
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
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

const (
	commandSuccessLog = `{"type":"result","success":true,"summary":"checked","branch_name":"tool/check","merge_request_url":"https://gitlab.com/team/repo/-/merge_requests/42"}`
	ownedCommandPod   = `{"metadata":{"name":"tool-pod","uid":"tool-pod-uid","ownerReferences":[{"kind":"Job","name":"tool-job","uid":"tool-job-uid","controller":true}]},"status":{"phase":"Succeeded","containerStatuses":[{"name":"agent","state":{"terminated":{"startedAt":"2026-12-05T10:00:00Z"}}}]}}`
)

func TestCommandJobDispatch(t *testing.T) {
	for _, tt := range []struct {
		name, configuredShadow string
		shadow                 bool
		wantArgv               []string
	}{
		{name: "shadow uses the configured shadow argv", shadow: true, configuredShadow: "shadow_command: [tool, check]", wantArgv: []string{"tool", "check"}},
		{name: "shadow refuses a missing shadow argv", shadow: true},
		{name: "live uses the normal argv", configuredShadow: "shadow_command: [tool, check]", wantArgv: []string{"tool", "apply"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := testConfig()
			cfg.Shadow = tt.shadow
			cfg.Engines.Default = command.Name
			var commandCfg command.Config
			require.NoError(t, yaml.Unmarshal([]byte("image: tool:v1\ncommand: [tool, apply]\nsecret_key_refs: {TOOL_TOKEN: {secret_name: tool-auth, key: token}}\n"+tt.configuredShadow), &commandCfg))
			cfg.Engines.Command = &commandCfg
			store := newShadowTestStore(t)
			k8s := fake.NewSimpleClientset()
			backend := newMockTicketing(nil)
			r := NewReconciler(cfg, testLogger(), WithTicketing(backend), WithTaskRunStore(store),
				WithEngine(command.New(commandCfg)), WithJobBuilder(jobbuilder.NewJobBuilder("test-ns")),
				WithK8sClient(k8s), WithNamespace("test-ns"))
			defer r.stopEarly()

			err := r.ProcessTicket(ctx, ticketing.Ticket{
				ID: "42", Title: "Run the tool", RepoURL: "https://gitlab.com/team/repo",
			})
			jobs, listErr := k8s.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{})
			require.NoError(t, listErr)
			if tt.wantArgv == nil {
				require.Error(t, err)
				require.Empty(t, jobs.Items)
				return
			}
			require.NoError(t, err)
			require.Len(t, jobs.Items, 1)
			agent := jobs.Items[0].Spec.Template.Spec.Containers[0]
			assert.Equal(t, tt.wantArgv, agent.Command)
			var flag, token *corev1.EnvVar
			for _, env := range agent.Env {
				switch env.Name {
				case command.ShadowEnv:
					require.Nil(t, flag)
					flag = &env
				case "TOOL_TOKEN":
					token = &env
				}
			}
			if !tt.shadow {
				require.Nil(t, flag)
				return
			}
			require.NotNil(t, flag)
			assert.True(t, flag.Value == "true" && flag.ValueFrom == nil, "expected a literal shadow flag")
			require.NotNil(t, token)
			require.NotNil(t, token.ValueFrom)
			assert.Equal(t, &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "tool-auth"}, Key: "token",
			}, token.ValueFrom.SecretKeyRef)
			assert.Empty(t, agent.EnvFrom)
		})
	}
}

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
	const finalLine = ` {"type":"result", "success":true, "summary":"checked", "diff":"a < b"} `
	tests := []struct {
		name          string
		fallback      bool
		shadow        bool
		followError   bool
		snapshotFails int32
		wantReads     int32
		wantFailure   bool
	}{
		{name: "fallback follows command pod logs", fallback: true},
		{name: "transport failure recovers from completed logs", followError: true, snapshotFails: 1, wantReads: 2},
		{name: "shadow stores the streamed result without writing to the ticket", shadow: true},
		{name: "shadow stores the recovered result without writing to the ticket", shadow: true, followError: true, wantReads: 1},
		{name: "unreadable logs never launch a fallback or retry", followError: true, snapshotFails: 10, wantReads: 3, wantFailure: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			tb := newMockTicketing(nil)
			cfg := testConfig()
			cfg.Shadow = tt.shadow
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
							return commandAPIResponse(http.StatusOK, "text/plain", finalLine+"\n"), nil
						}
					} else if reads.Add(1) > tt.snapshotFails {
						return commandAPIResponse(http.StatusOK, "text/plain", finalLine+"\n"), nil
					}
					return commandAPIResponse(http.StatusInternalServerError, "text/plain", "log unavailable"), nil
				default:
					return nil, fmt.Errorf("unexpected Kubernetes request: %s %s", req.Method, req.URL.Path)
				}
			})
			k8s := kubernetes.NewForConfigOrDie(&rest.Config{Host: "https://kubernetes.example", Transport: client.Transport})
			eng := commandEngine()
			opts := []ReconcilerOption{
				WithEngine(&mockEngine{name: "codex"}), WithTicketing(tb), WithJobBuilder(&mockJobBuilder{}),
				WithK8sClient(k8s), WithNamespace("test-ns"),
			}
			if tt.shadow {
				cfg.Engines.Command = &command.Config{
					Image: "tool:v1", Command: []string{"tool", "apply"}, ShadowCommand: []string{"tool", "check"},
				}
				eng = command.New(*cfg.Engines.Command)
				opts = append(opts, WithTaskRunStore(newShadowTestStore(t)))
			}
			r := NewReconciler(cfg, testLogger(), append(opts, WithEngine(eng))...)
			defer r.stopEarly()
			require.NoError(t, r.ProcessTicket(ctx, ticketing.Ticket{ID: "TICKET-1", Title: "Run the tool", RepoURL: "https://gitlab.com/team/repo"}))
			require.Len(t, r.taskRuns, 1)
			var tr *taskrun.TaskRun
			for _, run := range r.taskRuns {
				tr = run
			}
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
			if tt.shadow {
				runs, err := r.taskRunStore.ListByTicketID(ctx, "TICKET-1")
				require.NoError(t, err)
				require.Len(t, runs, 1)
				require.NotNil(t, runs[0].Result)
				assert.Equal(t, "checked", runs[0].Result.Summary)
				assert.Equal(t, finalLine, string(runs[0].Result.RawResult))
				assert.Empty(t, tb.markedProgress)
				assert.Empty(t, tb.markedComplete)
				assert.Empty(t, tb.markedFailed)
			} else {
				assert.Equal(t, []string{"TICKET-1"}, tb.markedComplete)
				require.NotNil(t, tr.Result)
				assert.Empty(t, tr.Result.RawResult)
			}
			require.NotNil(t, tr.Result)
			assert.Equal(t, "checked", tr.Result.Summary)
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
	cfg.Engines.Default = "command"
	cfg.Engines.FallbackEngines = []string{"codex", "command"}
	k8s := fake.NewSimpleClientset()
	r := NewReconciler(cfg, testLogger(), WithEngine(commandEngine()), WithEngine(&mockEngine{name: "codex"}), WithJobBuilder(&mockJobBuilder{}),
		WithK8sClient(k8s), WithNamespace("test-ns"))
	defer r.stopEarly()

	r.processFollowUpTask(ctx, reviewpoller.FollowUpRequest{TicketID: "TICKET-1", RepoURL: "https://gitlab.com/team/repo"})

	runs, err := r.taskRunStore.List(ctx)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, []string{"codex"}, runs[0].EngineChain)
	assert.Equal(t, "codex", runs[0].CurrentEngine)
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
