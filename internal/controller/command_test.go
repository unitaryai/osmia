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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	restfake "k8s.io/client-go/rest/fake"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/sessionstore"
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

func TestRepositorySecretRefusalFailsTaskRun(t *testing.T) {
	for _, tt := range []struct {
		name, repo               string
		approved, overwriteCache bool
	}{
		{name: "unmapped immediate launch", repo: "https://gitlab.com/team/unmapped"},
		{name: "invalid immediate launch", repo: "http://gitlab.com/team/repo"},
		{name: "SCP-style repository is refused by the command engine", repo: "git@gitlab.com:team/repo", approved: true},
		{name: "SSH repository is refused by the command engine", repo: "ssh://git@gitlab.com/team/repo", approved: true},
		{name: "unmapped approved launch", repo: "https://gitlab.com/team/unmapped", approved: true},
		{name: "unmapped approved launch after cache overwrite", repo: "https://gitlab.com/team/unmapped", approved: true, overwriteCache: true},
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
			store := &snapshotStore{MemoryStore: taskrun.NewMemoryStore()}
			sessions := sessionstore.NewPerTaskRunPVCStore(k8s, "test-ns", "", "", testLogger())
			r := NewReconciler(cfg, testLogger(), WithEngine(eng), WithTicketing(tb),
				WithJobBuilder(&mockJobBuilder{}), WithK8sClient(k8s), WithNamespace("test-ns"), WithTaskRunStore(store), WithSessionStore(sessions))
			defer r.stopEarly()

			ticket := ticketing.Ticket{ID: "TICKET-1", Title: "Run the tool", RepoURL: tt.repo}
			err := r.ProcessTicket(ctx, ticket)
			if tt.approved {
				require.NoError(t, err)
				runs, listErr := store.List(ctx)
				require.NoError(t, listErr)
				require.Len(t, runs, 1)
				if tt.overwriteCache {
					ticket.RepoURL = "https://gitlab.com/team/repo"
					r.ticketCache[ticket.ID] = ticket
				}
				err = r.ResolveApproval(ctx, runs[0].ID, true, "approver")
			}
			assert.ErrorIs(t, err, command.ErrNoRepositorySecret)
			runs, listErr := store.List(ctx)
			require.NoError(t, listErr)
			require.Len(t, runs, 1)
			assert.Equal(t, taskrun.StateFailed, runs[0].State)
			assert.True(t, runs[0].IsTerminal())
			assert.Empty(t, runs[0].JobName)
			for _, action := range k8s.Actions() {
				assert.False(t, action.Matches("create", "persistentvolumeclaims"), "refusal allocated a session PVC")
				assert.False(t, action.Matches("create", "jobs"), "refusal created a Job")
			}
			require.Len(t, tb.failReasons, 1)
			assert.Contains(t, tb.failReasons[0], "secret")
		})
	}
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
