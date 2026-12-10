package controller

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	restfake "k8s.io/client-go/rest/fake"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/metrics"
	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/sessionstore"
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

func TestCommandJobDispatch(t *testing.T) {
	for _, tt := range []struct {
		name, configuredShadow string
		shadow                 bool
		repositorySecrets      string
		contextRepoTokenSecret string
		wantError              string
		wantArgv               []string
	}{
		{name: "shadow uses the configured shadow argv", shadow: true, configuredShadow: "shadow_command: [tool, check]", wantArgv: []string{"tool", "check"}},
		{name: "shadow refuses a missing shadow argv", shadow: true, wantError: "requires shadow_command"},
		{
			name: "shadow records a repository secret refusal", shadow: true, configuredShadow: "shadow_command: [tool, check]",
			repositorySecrets: "repository_secrets: {https://gitlab.com/team/other: other-auth}\nsecret_key_refs: {TOOL_TOKEN: {per_repository: true, key: token}}\n",
			wantError:         command.ErrNoRepositorySecret.Error(),
		},
		{
			name: "shadow refuses an unmapped repository for a shadow reference", shadow: true, configuredShadow: "shadow_command: [tool, check]",
			repositorySecrets: "repository_secrets: {https://gitlab.com/team/other: other-auth}\nshadow_secret_key_refs: {GITLAB_TOKEN: {per_repository: true, key: token}}\n",
			wantError:         command.ErrNoRepositorySecret.Error(),
		},
		{
			name: "shadow refuses the live command SCM reference", shadow: true, configuredShadow: "shadow_command: [tool, check]",
			repositorySecrets: "secret_key_refs: {GITLAB_TOKEN: {secret_name: tool-auth, key: token}}\n",
			wantError:         "engine requests an SCM or Slack secret reference",
		},
		{
			name: "shadow refuses the live sidecar SCM reference", shadow: true, configuredShadow: "shadow_command: [tool, check]",
			repositorySecrets: "sidecars: [{name: session, run_as_user: 10001, secret_key_refs: {GITLAB_TOKEN: {secret_name: tool-auth, key: token}}}]\n",
			wantError:         "sidecar \"session\": engine requests an SCM or Slack secret reference",
		},
		{
			name: "shadow refuses duplicate command ref names", shadow: true, configuredShadow: "shadow_command: [tool, check]",
			repositorySecrets: "secret_key_refs: {REPO_TOKEN: {secret_name: repo-writer, key: token}}\n" +
				"shadow_secret_key_refs: {REPO_TOKEN: {secret_name: repo-reader, key: token}}\n",
			wantError: "environment variable \"REPO_TOKEN\" is configured in both secret_key_refs and shadow_secret_key_refs",
		},
		{
			name: "shadow refuses duplicate sidecar ref names", shadow: true, configuredShadow: "shadow_command: [tool, check]",
			repositorySecrets: "sidecars:\n  - name: session\n    run_as_user: 10001\n" +
				"    secret_key_refs: {REPO_TOKEN: {secret_name: repo-writer, key: token}}\n" +
				"    shadow_secret_key_refs: {REPO_TOKEN: {secret_name: repo-reader, key: token}}\n",
			wantError: "sidecar \"session\": environment variable \"REPO_TOKEN\" is configured in both secret_key_refs and shadow_secret_key_refs",
		},
		{
			name: "shadow refuses a sidecar repository key in the command", shadow: true, configuredShadow: "shadow_command: [tool, check]",
			repositorySecrets: "repository_secrets: {https://gitlab.com/team/repo: repo-auth}\n" +
				"shadow_secret_key_refs: {GITLAB_TOKEN: {per_repository: true, key: writer}}\n" +
				"sidecars: [{name: session, run_as_user: 10001, secret_key_refs: {SESSION_TOKEN: {per_repository: true, key: writer}}}]\n",
			wantError: "shadow reference \"GITLAB_TOKEN\" resolves to the same Secret key as a live reference",
		},
		{
			name: "shadow refuses a command repository key in a sidecar", shadow: true, configuredShadow: "shadow_command: [tool, check]",
			repositorySecrets: "repository_secrets: {https://gitlab.com/team/repo: repo-auth}\n" +
				"secret_key_refs: {TOOL_TOKEN: {per_repository: true, key: writer}}\n" +
				"sidecars: [{name: session, run_as_user: 10001, shadow_secret_key_refs: {GITLAB_TOKEN: {per_repository: true, key: writer}}}]\n",
			wantError: "sidecar \"session\": shadow reference \"GITLAB_TOKEN\" resolves to the same Secret key as a live reference",
		},
		{
			name: "shadow refuses a static ref matching a resolved live repository ref", shadow: true, configuredShadow: "shadow_command: [tool, check]",
			repositorySecrets: "repository_secrets: {https://gitlab.com/team/repo: repo-auth}\n" +
				"shadow_secret_key_refs: {GITLAB_TOKEN: {secret_name: repo-auth, key: writer}}\n" +
				"sidecars: [{name: session, run_as_user: 10001, secret_key_refs: {SESSION_TOKEN: {per_repository: true, key: writer}}}]\n",
			wantError: "shadow reference \"GITLAB_TOKEN\" resolves to the same Secret key as a live reference",
		},
		{
			name: "shadow refuses a static ref matching a live static ref", shadow: true, configuredShadow: "shadow_command: [tool, check]",
			repositorySecrets: "secret_key_refs: {TOOL_TOKEN: {secret_name: repo-auth, key: writer}}\n" +
				"sidecars: [{name: session, run_as_user: 10001, shadow_secret_key_refs: {GITLAB_TOKEN: {secret_name: repo-auth, key: writer}}}]\n",
			wantError: "sidecar \"session\": shadow reference \"GITLAB_TOKEN\" resolves to the same Secret key as a live reference",
		},
		{
			name: "shadow refuses a static ref matching another repository's live ref", shadow: true, configuredShadow: "shadow_command: [tool, check]",
			repositorySecrets: "repository_secrets: {https://gitlab.com/team/repo: repo-auth, https://gitlab.com/team/other: other-auth}\n" +
				"secret_key_refs: {TOOL_TOKEN: {per_repository: true, key: writer}}\n" +
				"sidecars: [{name: session, run_as_user: 10001, shadow_secret_key_refs: {GITLAB_TOKEN: {secret_name: other-auth, key: writer}}}]\n",
			wantError: "sidecar \"session\": shadow reference \"GITLAB_TOKEN\" resolves to the same Secret key as a live reference",
		},
		{
			name: "shadow refuses the context repository clone Secret", shadow: true, configuredShadow: "shadow_command: [tool, check]",
			repositorySecrets:      "shadow_secret_key_refs: {GITLAB_TOKEN: {secret_name: context-repo-auth, key: token}}\n",
			contextRepoTokenSecret: "context-repo-auth",
			wantError:              "engine requests a credential outside the model credentials allowed in shadow mode",
		},
		{name: "live uses the normal argv", configuredShadow: "shadow_command: [tool, check]", wantArgv: []string{"tool", "apply"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := testConfig()
			cfg.Shadow = tt.shadow
			cfg.Engines.Default = command.Name
			cfg.ReviewTasks.ContextRepoClone.TokenSecret = tt.contextRepoTokenSecret
			var commandCfg command.Config
			credentialConfig := tt.repositorySecrets
			if credentialConfig == "" {
				credentialConfig = "secret_key_refs: {TOOL_TOKEN: {secret_name: tool-auth, key: token}}\n"
			}
			require.NoError(t, yaml.Unmarshal([]byte("image: tool:v1\ncommand: [tool, apply]\n"+credentialConfig+tt.configuredShadow), &commandCfg))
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
				require.ErrorContains(t, err, tt.wantError)
				require.Empty(t, jobs.Items)
				runs, err := store.ListByTicketID(ctx, "42")
				require.NoError(t, err)
				require.Len(t, runs, 1)
				assert.Equal(t, taskrun.StateFailed, runs[0].State)
				require.NotNil(t, runs[0].Result)
				assert.Contains(t, runs[0].Result.Summary, tt.wantError)
				assert.Empty(t, backend.markedFailed)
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
	const reportedFailure = `{"type": "result", "success": false, "summary": "admission_refused"}`
	const waiting = `"waiting":{"reason":"ImagePullBackOff"}`
	tests := []struct {
		name, log, pods, followPods, wantReason                                          string
		legacy, jobFailed, deadline, follow, renamed, wantRetry, wantFailure, noFallback bool
	}{
		{name: "no result", wantFailure: true},
		{name: "null summary", log: `{"type":"result","success":true,"summary":null}`, wantFailure: true},
		{name: "null summary in followed logs", log: `{"type":"result","success":true,"summary":null}`, follow: true, wantFailure: true},
		{name: "trailing diagnostic", log: commandSuccessLog + "\ncleanup diagnostic\n", follow: true, renamed: true, wantFailure: true},
		{name: "reported failure preserves the tool summary", log: reportedFailure, wantFailure: true, noFallback: true, wantReason: "admission_refused"},
		{name: "reported failure permits fallback", log: reportedFailure, wantRetry: true},
		{name: "reported failure with non-zero exit preserves the tool summary", jobFailed: true, log: reportedFailure, wantFailure: true, noFallback: true, wantReason: "admission_refused"},
		{name: "failed Job cannot succeed on a valid result", jobFailed: true, log: commandSuccessLog, wantFailure: true, wantReason: "job exited"},
		{name: "timed-out Job cannot succeed on a valid result", jobFailed: true, deadline: true, log: commandSuccessLog, wantFailure: true, wantReason: "job exited"},
		{name: "completed before the reader started", log: "diagnostic on stderr\n" + commandSuccessLog},
		{name: "replacement pod supersedes cached result", log: commandSuccessLog, follow: true, pods: strings.Replace(ownedCommandPod, "Succeeded", "Failed", 1) + "," + strings.ReplaceAll(ownedCommandPod, "tool-pod", "replacement-pod")},
		{name: "another Job cannot supply result", log: commandSuccessLog, pods: strings.ReplaceAll(ownedCommandPod, "tool-job-uid", "different-job-uid"), wantFailure: true},
		{name: "multiple successful pods make outcome unknown", log: commandSuccessLog, pods: ownedCommandPod + "," + strings.ReplaceAll(ownedCommandPod, "tool-pod", "replacement-pod"), wantFailure: true},
		{name: "crash-loop waiting status blocks fallback", jobFailed: true, pods: strings.Replace(neverStartedCommandPod, "ImagePullBackOff", "CrashLoopBackOff", 1), wantFailure: true, wantReason: "job exited"},
		{name: "unknown termination blocks fallback", jobFailed: true, pods: strings.Replace(neverStartedCommandPod, `"waiting":{"reason":"ImagePullBackOff"}`, `"terminated":{"reason":"ContainerStatusUnknown","exitCode":137}`, 1), log: reportedFailure, wantFailure: true, wantReason: "job exited"},
		{name: "pre-start deadline permits fallback", jobFailed: true, pods: neverStartedCommandPod, wantRetry: true},
		{name: "deadline before any pod exists permits fallback", jobFailed: true, pods: " ", wantRetry: true},
		{name: "started command with unknown result blocks fallback", jobFailed: true, wantFailure: true},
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
					following := strings.HasPrefix(req.URL.Query().Get("labelSelector"), batchv1.JobNameLabel+"=")
					if tt.followPods != "" && (pods == "" || following) {
						pods = tt.followPods
					}
					if following && tt.follow && strings.Contains(pods, "replacement-pod") {
						pods = strings.Replace(ownedCommandPod, "Succeeded", "Failed", 1)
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
			require.NotNil(t, tr.Result)
			if !tt.legacy {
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
	const shadowResult = ` {"type":"result", "success":true, "summary":"checked", "diff":"a < b"} `
	const costLog = "{\"type\":\"cost\",\"input_tokens\":10,\"output_tokens\":5,\"cost_usd\":0.01}\n" +
		"{\"type\":\"cost\",\"input_tokens\":20,\"output_tokens\":7,\"cost_usd\":0.02}\n"
	tests := []struct {
		name          string
		fallback      bool
		shadow        bool
		followError   bool
		snapshotFails int32
		wantFailure   bool
		costLog       string
		reportedCost  string
		wantCost      float64
		wantTokens    *engine.TokenUsage
	}{
		{name: "fallback follows command pod logs", fallback: true, snapshotFails: 10},
		{name: "transport failure recovers from completed logs", followError: true, snapshotFails: 1},
		{name: "shadow stores the streamed result without writing to the ticket", shadow: true, snapshotFails: 10},
		{name: "shadow stores the recovered result without writing to the ticket", shadow: true, followError: true},
		{name: "transport failure recovers result and latest cost from completed logs", followError: true, snapshotFails: 1, costLog: costLog,
			wantCost: 0.02, wantTokens: &engine.TokenUsage{InputTokens: 20, OutputTokens: 7}},
		{name: "completed logs without cost record no usage", followError: true},
		{name: "streamed result carries the command's reported cost", snapshotFails: 10, reportedCost: "2.19", wantCost: 2.19},
		{name: "completed logs carry the command's reported cost", followError: true, reportedCost: "2.19", wantCost: 2.19},
		{name: "a larger streamed cost outweighs a smaller reported total", followError: true, snapshotFails: 1, costLog: costLog, reportedCost: "0.01",
			wantCost: 0.02, wantTokens: &engine.TokenUsage{InputTokens: 20, OutputTokens: 7}},
		{name: "unreadable logs never launch a fallback or retry", followError: true, snapshotFails: 10, wantFailure: true},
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
			resultLog := commandSuccessLog
			if tt.reportedCost != "" {
				resultLog = strings.TrimSuffix(resultLog, "}") + `,"total_cost_usd":` + tt.reportedCost + "}"
			}
			commandCfg := command.Config{
				Image: "tool:v1", Command: []string{"tool"},
				RepositorySecrets: map[string]string{"https://gitlab.com/team/repo": "repo-auth"},
				SecretKeyRefs:     map[string]engine.SecretKeyRef{"TOKEN": {PerRepository: true, Key: "token"}},
			}
			opts := []ReconcilerOption{WithEngine(&mockEngine{name: "codex"}), WithTicketing(tb),
				WithJobBuilder(&mockJobBuilder{}), WithNamespace("test-ns")}
			if tt.shadow {
				resultLog = shadowResult + "\n"
				commandCfg.Command = []string{"tool", "apply"}
				commandCfg.ShadowCommand = []string{"tool", "check"}
				cfg.Engines.Command = &commandCfg
				opts = append(opts, WithTaskRunStore(newShadowTestStore(t)))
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
							return commandAPIResponse(http.StatusOK, "text/plain", resultLog), nil
						}
					} else if reads.Add(1) > tt.snapshotFails {
						return commandAPIResponse(http.StatusOK, "text/plain", tt.costLog+resultLog), nil
					}
					return commandAPIResponse(http.StatusInternalServerError, "text/plain", "log unavailable"), nil
				default:
					return nil, fmt.Errorf("unexpected Kubernetes request: %s %s", req.Method, req.URL.Path)
				}
			})
			k8s := kubernetes.NewForConfigOrDie(&rest.Config{Host: "https://kubernetes.example", Transport: client.Transport})
			r := NewReconciler(cfg, testLogger(), append(opts, WithEngine(command.New(commandCfg)), WithK8sClient(k8s))...)
			defer r.stopEarly()
			require.NoError(t, r.ProcessTicket(ctx, ticketing.Ticket{ID: "TICKET-1", Title: "Run the tool", RepoURL: "https://gitlab.com/team/repo"}))
			tr := r.taskRuns["TICKET-1-1"]
			if tt.shadow {
				require.Len(t, r.taskRuns, 1)
				for _, run := range r.taskRuns {
					tr = run
				}
			}
			require.NotNil(t, tr)
			if tt.fallback {
				r.ticketCache[tr.TicketID] = ticketing.Ticket{ID: tr.TicketID, RepoURL: "https://gitlab.com/team/unmapped"}
			}
			r.checkJobStatus(ctx, tr)
			wantJobs := int32(1)
			if tt.fallback {
				wantJobs = 2
				require.Equal(t, "command", tr.CurrentEngine)
				r.checkJobStatus(ctx, tr)
			}

			assert.Equal(t, int32(1), follows.Load())
			assert.Equal(t, wantJobs, jobs.Load())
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
				assert.Equal(t, shadowResult, string(runs[0].Result.RawResult))
				assert.Empty(t, tb.markedProgress)
				assert.Empty(t, tb.markedComplete)
				assert.Empty(t, tb.markedFailed)
				return
			}
			assert.Equal(t, []string{"TICKET-1"}, tb.markedComplete)
			require.NotNil(t, tr.Result)
			assert.Equal(t, commandSummary+"\n\n"+commandMRURL, tr.Result.Summary)
			saved, err := r.taskRunStore.Get(ctx, tr.ID)
			require.NoError(t, err)
			assert.Equal(t, command.Name, saved.ResultEngine)
			assert.Equal(t, "tool/check", saved.Result.BranchName)
			assert.Empty(t, tr.Result.RawResult)
			assert.Equal(t, tt.wantCost, tr.Result.CostEstimateUSD)
			assert.Equal(t, tt.wantTokens, tr.Result.TokenUsage)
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
	cfg.ReviewResponse.Enabled = true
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

	shadow := succeeded("shadow", mrURL, time.Now())
	shadow.Shadow = true
	shadow.TicketID = "TICKET-2"
	shadow.RepoURL, shadow.Result.BranchName = repoURL, branch
	require.NoError(t, store.Save(ctx, shadow))

	backend := commandReviewSCM{status: scm.PullRequest{State: "open", BranchName: branch, SourceRepoURL: repoURL, HeadSHA: "0123456789012345678901234567890123456789"}, comments: []scm.ReviewComment{{
		ID: "comment-1", Author: "review-bot", FilePath: "main.go", Line: 3, Body: body, Created: time.Now(),
	}}}
	poller := reviewpoller.New(config.ReviewResponseConfig{}, reviewpoller.NewRuleBasedClassifier(nil), testLogger()).WithSCMBackend(&backend)
	cfg := testConfig()
	cfg.ReviewResponse.Enabled = true
	cfg.Engines.Default = "codex"
	cfg.Engines.Command = &command.Config{
		Image: "tool:v1", Command: []string{"tool"},
		RepositorySecrets: map[string]string{repoURL: "repo-auth"},
		Volumes:           []engine.VolumeMount{{Name: "review-comments"}},
		Sidecars: []engine.Sidecar{{
			Name: "session", RunAsUser: 10001,
			VolumeMounts:  []engine.SidecarMount{{Name: "review-comments", MountPath: "/session"}},
			SecretKeyRefs: map[string]engine.SecretKeyRef{"SESSION_TOKEN": {PerRepository: true, Key: "token"}},
		}},
	}
	cfg.Execution.ServiceAccountName = "review-agent"
	builder := jobbuilder.NewJobBuilder("test-ns", jobbuilder.WithServiceAccountName(cfg.Execution.ServiceAccountName))
	r := NewReconciler(cfg, testLogger(), WithEngine(command.New(*cfg.Engines.Command)), WithEngine(&mockEngine{name: "codex"}),
		WithJobBuilder(builder), WithK8sClient(k8s), WithNamespace("test-ns"),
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
	require.Equal(t, "review-agent", pod.Spec.ServiceAccountName)
	require.NotNil(t, pod.Spec.AutomountServiceAccountToken)
	require.False(t, *pod.Spec.AutomountServiceAccountToken)
	require.Len(t, pod.Spec.InitContainers, 1)
	sidecar := pod.Spec.InitContainers[0]
	require.Equal(t, "session", sidecar.Name)
	require.Len(t, sidecar.VolumeMounts, 1)
	require.Equal(t, "review-comments", sidecar.VolumeMounts[0].Name)
	require.Len(t, sidecar.Env, 1)
	require.NotNil(t, sidecar.Env[0].ValueFrom)
	ref := sidecar.Env[0].ValueFrom.SecretKeyRef
	require.NotNil(t, ref)
	require.True(t, ref.Name == "repo-auth" && ref.Key == "token", "sidecar must reference the repository's Secret")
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
	require.Len(t, pod.Spec.Volumes, 2)
	require.Equal(t, sidecar.VolumeMounts[0].Name, pod.Spec.Volumes[0].Name)
	require.NotNil(t, pod.Spec.Volumes[0].EmptyDir)
	volume := pod.Spec.Volumes[1]
	require.Equal(t, mount.Name, volume.Name)
	require.NotEqual(t, sidecar.VolumeMounts[0].Name, volume.Name)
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
	cfg.Engines.Default, cfg.Engines.FallbackEngines = "codex", []string{"aider"}
	k8s := fake.NewSimpleClientset()
	r := NewReconciler(cfg, testLogger(), WithEngine(commandEngine()), WithEngine(&mockEngine{name: cfg.Engines.Default}),
		WithEngine(&mockEngine{name: "aider"}), WithJobBuilder(&mockJobBuilder{}), WithK8sClient(k8s), WithTicketing(newMockTicketing(nil)),
		WithTournamentCoordinator(tournament.NewCoordinator(testLogger())))
	defer r.stopEarly()

	ticket := ticketing.Ticket{ID: "TICKET-1", Title: "Compare fixes", RepoURL: "https://gitlab.com/team/repo"}
	require.ErrorContains(t, r.ProcessTicket(context.Background(), ticket), "no eligible judge engine")
	assert.Empty(t, k8s.Actions())
}

func TestRepositorySecretRefusalFailsTaskRun(t *testing.T) {
	for _, tt := range []struct {
		name, repo string
		approved   bool
	}{
		{name: "unmapped immediate launch", repo: "https://gitlab.com/team/unmapped"},
		{name: "unmapped approved launch after cache overwrite", repo: "https://gitlab.com/team/unmapped", approved: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := testConfig()
			cfg.Engines.Default = command.Name
			if tt.approved {
				cfg.GuardRails.ApprovalGates = []string{"pre_start"}
			}
			eng := command.New(command.Config{
				Image: "tool:v1", Command: []string{"tool"},
				RepositorySecrets: map[string]string{"https://gitlab.com/team/repo": "repo-auth"},
				SecretKeyRefs:     map[string]engine.SecretKeyRef{"TOKEN": {PerRepository: true, Key: "token"}},
			})
			tb := newMockTicketing(nil)
			k8s := fake.NewSimpleClientset()
			store := taskrun.NewMemoryStore()
			sessions := sessionstore.NewPerTaskRunPVCStore(k8s, "test-ns", "", "", testLogger())
			r := NewReconciler(cfg, testLogger(), WithEngine(eng), WithTicketing(tb),
				WithJobBuilder(&mockJobBuilder{}), WithK8sClient(k8s), WithNamespace("test-ns"), WithTaskRunStore(store), WithSessionStore(sessions))
			defer r.stopEarly()

			ticket := ticketing.Ticket{ID: "TICKET-1", Title: "Run the tool", RepoURL: tt.repo}
			before := testutil.ToFloat64(metrics.ActiveJobs)
			t.Cleanup(func() { metrics.ActiveJobs.Set(before) })
			err := r.ProcessTicket(ctx, ticket)
			if tt.approved {
				require.NoError(t, err)
				runs, listErr := store.List(ctx)
				require.NoError(t, listErr)
				require.Len(t, runs, 1)
				ticket.RepoURL = "https://gitlab.com/team/repo"
				r.ticketCache[ticket.ID] = ticket
				err = r.ResolveApproval(ctx, runs[0].ID, true, "approver")
			}
			assert.ErrorIs(t, err, command.ErrNoRepositorySecret)
			runs, listErr := store.List(ctx)
			require.NoError(t, listErr)
			require.Len(t, runs, 1)
			assert.Equal(t, taskrun.StateFailed, runs[0].State)
			assert.True(t, runs[0].IsTerminal())
			assert.Contains(t, runs[0].FailureReason, command.ErrNoRepositorySecret.Error())
			assert.Empty(t, runs[0].JobName)
			for _, action := range k8s.Actions() {
				assert.False(t, action.Matches("create", "persistentvolumeclaims"), "refusal allocated a session PVC")
				assert.False(t, action.Matches("create", "jobs"), "refusal created a Job")
			}
			assert.Equal(t, []string{ticket.ID}, tb.markedFailed)
			assert.InDelta(t, before, testutil.ToFloat64(metrics.ActiveJobs), 0, "refused new launch must leave the active-job gauge unchanged")
		})
	}
}

func TestRepositorySecretRefusalReleasesActiveRetryJob(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig()
	cfg.Engines.Default = command.Name
	const repo = "https://gitlab.com/team/repo"
	engineConfig := command.Config{
		Image: "tool:v1", Command: []string{"tool"},
		RepositorySecrets: map[string]string{repo: "repo-auth"},
		SecretKeyRefs:     map[string]engine.SecretKeyRef{"TOKEN": {PerRepository: true, Key: "token"}},
	}
	r := NewReconciler(cfg, testLogger(), WithEngine(command.New(engineConfig)),
		WithTicketing(newMockTicketing(nil)), WithJobBuilder(&mockJobBuilder{}),
		WithK8sClient(fake.NewSimpleClientset()), WithNamespace("test-ns"))
	defer r.stopEarly()

	before := testutil.ToFloat64(metrics.ActiveJobs)
	t.Cleanup(func() { metrics.ActiveJobs.Set(before) })
	ticket := ticketing.Ticket{ID: "TICKET-1", Title: "Run the tool", RepoURL: repo}
	require.NoError(t, r.ProcessTicket(ctx, ticket))
	runs, err := r.taskRunStore.List(ctx)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	tr, ok := r.GetTaskRun(runs[0].IdempotencyKey)
	require.True(t, ok)
	require.InDelta(t, before+1, testutil.ToFloat64(metrics.ActiveJobs), 0)

	engineConfig.RepositorySecrets = map[string]string{"https://gitlab.com/team/other": "other-auth"}
	r.engines[command.Name] = command.New(engineConfig)
	require.NoError(t, r.retryOrFinishFailedRun(ctx, tr, "initial job failed", true))

	assert.True(t, tr.IsTerminal())
	assert.Contains(t, tr.FailureReason, command.ErrNoRepositorySecret.Error())
	assert.InDelta(t, before, testutil.ToFloat64(metrics.ActiveJobs), 0, "refused retry must release exactly one active job")
}

func TestRepositoryUserinfoIsNeverSaved(t *testing.T) {
	for _, tt := range []struct {
		name     string
		approval bool
	}{
		{name: "immediate launch"},
		{name: "pre-start approval", approval: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := testConfig()
			cfg.Engines.Default = command.Name
			if tt.approval {
				cfg.GuardRails.ApprovalGates = []string{"pre_start"}
			}
			eng := command.New(command.Config{
				Image: "tool:v1", Command: []string{"tool"},
				RepositorySecrets: map[string]string{"https://gitlab.com/team/repo": "repo-auth"},
				SecretKeyRefs:     map[string]engine.SecretKeyRef{"TOKEN": {PerRepository: true, Key: "token"}},
			})
			store, err := taskrun.NewSQLiteStore(ctx, filepath.Join(t.TempDir(), "taskruns.db"), testLogger())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			k8s := fake.NewSimpleClientset()
			r := NewReconciler(cfg, testLogger(), WithEngine(eng), WithTicketing(newMockTicketing(nil)),
				WithJobBuilder(&mockJobBuilder{}), WithK8sClient(k8s), WithNamespace("test-ns"), WithTaskRunStore(store))
			defer r.stopEarly()

			err = r.ProcessTicket(ctx, ticketing.Ticket{
				ID: "TICKET-1", Title: "Run the tool", RepoURL: "https://example-user:fixture@gitlab.com/team/repo",
			})
			runs, listErr := store.List(ctx)
			require.NoError(t, listErr)
			require.Len(t, runs, 1)
			assert.False(t, strings.Contains(runs[0].RepoURL, "@"), "SQLite stored repository userinfo")
			assert.ErrorIs(t, err, command.ErrNoRepositorySecret)
			assert.Equal(t, taskrun.StateFailed, runs[0].State)
			assert.Zero(t, len(k8s.Actions()))
		})
	}
}

func TestCommandMaxRetriesLimitsRelaunch(t *testing.T) {
	for _, tt := range []struct {
		name, setting string
		wantJobs      int
		wantState     taskrun.State
	}{
		{name: "default relaunches once", wantJobs: 2, wantState: taskrun.StateRunning},
		{name: "zero never relaunches", setting: "max_retries: 0\n", wantJobs: 1, wantState: taskrun.StateFailed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := testConfig()
			cfg.Engines.Default = command.Name
			var commandCfg command.Config
			require.NoError(t, yaml.Unmarshal([]byte("image: tool:v1\ncommand: [tool]\n"+tt.setting), &commandCfg))
			cfg.Engines.Command = &commandCfg
			k8s := fake.NewSimpleClientset()
			r := NewReconciler(cfg, testLogger(), WithTicketing(newMockTicketing(nil)), WithTaskRunStore(taskrun.NewMemoryStore()),
				WithEngine(command.New(commandCfg)), WithJobBuilder(jobbuilder.NewJobBuilder("test-ns")),
				WithK8sClient(k8s), WithNamespace("test-ns"))
			defer r.stopEarly()
			require.NoError(t, r.ProcessTicket(ctx, ticketing.Ticket{ID: "42", Title: "Run the tool", RepoURL: "https://gitlab.com/team/repo"}))
			require.Len(t, r.taskRuns, 1)
			var tr *taskrun.TaskRun
			for _, run := range r.taskRuns {
				tr = run
			}
			r.cancelStreamReader(tr.ID)
			r.mu.Lock()
			tr.Result = &engine.TaskResult{Success: false, Summary: "not_fixed"}
			r.mu.Unlock()

			r.handleJobComplete(ctx, tr)

			jobs, err := k8s.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			assert.Len(t, jobs.Items, tt.wantJobs)
			assert.Equal(t, tt.wantState, tr.State)
		})
	}
}
