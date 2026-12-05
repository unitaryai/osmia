package controller

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	restfake "k8s.io/client-go/rest/fake"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/tournament"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

const commandSuccessLog = `{"type":"result","success":true,"summary":"checked","branch_name":"tool/check","merge_request_url":"https://gitlab.com/team/repo/-/merge_requests/42"}`

func TestCommandJobCompletion(t *testing.T) {
	const missingResult = "command did not emit a valid final result"
	tests := []struct {
		name       string
		log        string
		wantReason string
		legacy     bool
		jobFailed  bool
		otherName  bool
		noReader   bool
	}{
		{name: "missing result", log: "{\"type\":\"system\"}\n", wantReason: missingResult},
		{name: "invalid result", log: `{"type":"result","success":true,"summary":null}`, wantReason: missingResult},
		{name: "stderr after stdout result", log: commandSuccessLog + "\ncleanup diagnostic on stderr\n", wantReason: missingResult},
		{name: "command format under another engine name still requires the final line", log: commandSuccessLog + "\ncleanup diagnostic on stderr\n", wantReason: missingResult, otherName: true},
		{name: "reported failure", log: `{"type":"result","success":false,"summary":"check failed"}`, wantReason: "agent reported failure: check failed"},
		{name: "reported failure with non-zero exit", log: `{"type":"result","success":false,"summary":"check failed"}`, wantReason: "agent reported failure: check failed", jobFailed: true},
		{name: "stderr before stdout result", log: "diagnostic on stderr\n" + commandSuccessLog + "\n"},
		{name: "completed before the reader started", log: commandSuccessLog + "\n", noReader: true},
		{name: "legacy engine without result", legacy: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			tb := newMockTicketing(nil)
			var eng engine.ExecutionEngine = command.New(command.Config{Image: "tool:v1", Command: []string{"tool"}})
			if tt.legacy {
				eng = &mockEngine{name: "claude-code"}
			}
			if tt.otherName {
				eng = renamedCommandEngine{commandEngine()}
			}
			client := restfake.CreateHTTPClient(func(req *http.Request) (*http.Response, error) {
				contentType, body := "application/json", ""
				switch req.URL.Path {
				case "/api/v1/namespaces/test-ns/pods":
					body = `{"kind":"PodList","apiVersion":"v1","items":[{"metadata":{"name":"tool-pod"},"status":{"containerStatuses":[{"name":"agent","state":{"terminated":{}}}]}}]}`
				case "/api/v1/namespaces/test-ns/pods/tool-pod/log":
					contentType, body = "text/plain", tt.log
				case "/apis/batch/v1/namespaces/test-ns/jobs/tool-job":
					condition := "Complete"
					if tt.jobFailed {
						condition = "Failed"
					}
					body = fmt.Sprintf(`{"kind":"Job","apiVersion":"batch/v1","status":{"conditions":[{"type":%q,"status":"True","message":"job exited"}]}}`, condition)
				default:
					return nil, fmt.Errorf("unexpected Kubernetes request: %s %s", req.Method, req.URL.Path)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{contentType}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			})
			k8s := kubernetes.NewForConfigOrDie(&rest.Config{Host: "https://kubernetes.example", Transport: client.Transport})
			r := NewReconciler(testConfig(), testLogger(), WithEngine(eng), WithTicketing(tb), WithK8sClient(k8s), WithNamespace("test-ns"))
			defer r.stopEarly()
			tr := taskrun.New("tr-1", "key-1", "TICKET-1", eng.Name())
			tr.CurrentEngine, tr.JobName, tr.MaxRetries = eng.Name(), "tool-job", 0
			require.NoError(t, tr.Transition(taskrun.StateRunning))

			require.True(t, r.engineEmitsStream(eng.Name()))
			if !tt.noReader {
				r.startStreamReader(ctx, tr)
			}
			r.checkJobStatus(ctx, tr)

			if tt.wantReason != "" {
				assert.Equal(t, taskrun.StateFailed, tr.State)
				assert.Equal(t, []string{tt.wantReason}, tb.failReasons)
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
					return commandAPIResponse(http.StatusOK, "application/json", fmt.Sprintf(`{"kind":"Job","apiVersion":"batch/v1","status":{"conditions":[{"type":%q,"status":"True","message":"job exited"}]}}`, condition)), nil
				case strings.HasSuffix(req.URL.Path, "/pods"):
					return commandAPIResponse(http.StatusOK, "application/json", `{"kind":"PodList","apiVersion":"v1","items":[{"metadata":{"name":"tool-pod"},"status":{"containerStatuses":[{"name":"agent","state":{"terminated":{}}}]}}]}`), nil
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
				assert.Equal(t, []string{"could not read completed command pod logs"}, tb.failReasons)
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

func TestReviewFollowUpRefusesCommand(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig()
	cfg.Engines.Default = "command"
	k8s := fake.NewSimpleClientset()
	r := NewReconciler(cfg, testLogger(), WithEngine(commandEngine()), WithJobBuilder(&mockJobBuilder{}),
		WithK8sClient(k8s), WithNamespace("test-ns"))
	defer r.stopEarly()

	r.processFollowUpTask(ctx, reviewpoller.FollowUpRequest{TicketID: "TICKET-1", RepoURL: "https://gitlab.com/team/repo"})

	assert.Empty(t, k8s.Actions())
}

func TestTournamentJudgeRefusesCommand(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig()
	cfg.CompetitiveExecution = config.CompetitiveExecutionConfig{Enabled: true, DefaultCandidates: 2, JudgeEngine: "command"}
	cfg.Engines.Default, cfg.Engines.FallbackEngines = "codex", []string{"aider"}
	coordinator := tournament.NewCoordinator(testLogger())
	k8s := fake.NewSimpleClientset()
	store := taskrun.NewMemoryStore()
	r := NewReconciler(cfg, testLogger(), WithEngine(commandEngine()), WithEngine(&mockEngine{name: "aider"}),
		WithEngine(&mockEngine{name: "codex"}), WithJobBuilder(&mockJobBuilder{}), WithK8sClient(k8s), WithNamespace("test-ns"),
		WithTicketing(newMockTicketing(nil)), WithTaskRunStore(store), WithTournamentCoordinator(coordinator))
	defer r.stopEarly()

	ticket := ticketing.Ticket{ID: "TICKET-1", Title: "Compare fixes", RepoURL: "https://gitlab.com/team/repo"}
	require.NoError(t, r.launchTournament(ctx, ticket))
	runs, err := store.List(ctx)
	require.NoError(t, err)
	require.Len(t, runs, 2)
	tournamentID := runs[0].TournamentID
	for _, run := range runs {
		_, err := coordinator.OnCandidateComplete(ctx, tournamentID, &tournament.CandidateResult{TaskRunID: run.ID, Engine: run.CurrentEngine, Success: true})
		require.NoError(t, err)
	}
	k8s.ClearActions()

	r.launchJudge(ctx, tournamentID)

	assert.Equal(t, tournament.StateCancelled, coordinator.GetTournament(tournamentID).State)
	assert.Empty(t, k8s.Actions())
}
