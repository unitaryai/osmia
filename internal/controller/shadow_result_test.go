package controller

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

func TestShadowClaudeUsesAuthoritativeResult(t *testing.T) {
	const structured = `{"success":false,"summary":"structured result","tests_failed":1,"result":{"checks":3}}`
	const fallback = `{"success":false,"summary":"termination result","checks":3}`
	for _, tc := range []struct {
		name, extraLog, termination, wantSummary string
	}{
		{"structured", `{"type":"result","total_cost_usd":0.05,"usage":{"input_tokens":120,"output_tokens":45},"structured_output":` + structured + "}", `{"success":true,"summary":"wrong termination result"}`, "structured result"},
		{"fallback", `{"type":"result","structured_output":{"summary":"missing success"}}`, fallback, "termination result"},
		{"expired", "", fallback, "termination result"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var resultReads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("follow") != "true" && resultReads.Add(1) == 1 {
					http.Error(w, "temporary log API failure", http.StatusServiceUnavailable)
					return
				}
				if tc.name == "expired" {
					return
				}
				_, _ = fmt.Fprintln(w, `{"type":"result","is_error":false,"result":"CLI exited cleanly"}`)
				_, _ = fmt.Fprintln(w, strings.Repeat("x", (1<<20)+1))
				if tc.name == "fallback" {
					_, _ = fmt.Fprintln(w, `{"type":"cost","input_tokens":120,"output_tokens":45,"cost_usd":0.05}`)
				}
				_, _ = fmt.Fprintln(w, tc.extraLog)
			}))
			defer server.Close()
			store := newShadowTestStore(t)
			k8s := fake.NewSimpleClientset()
			var boundedRead atomic.Bool
			logClient := kubernetes.NewForConfigOrDie(&rest.Config{
				Host: server.URL,
				WrapTransport: func(transport http.RoundTripper) http.RoundTripper {
					return shadowDeadlineTransport{transport, &boundedRead, tc.name == "expired"}
				},
			})
			reconciler := newShadowTestReconciler(newMockTicketing(nil), store, k8s,
				WithEngine(&mockEngine{name: "claude-code"}), WithK8sClient(shadowLogClient{k8s, logClient}))
			defer reconciler.stopEarly()
			reconciler.config.Engines.Default = "claude-code"

			require.NoError(t, reconciler.ProcessTicket(t.Context(), ticketing.Ticket{
				ID: "42", Title: "Read logs", RepoURL: "https://github.com/org/repo",
			}))
			setShadowJobOutcome(t, k8s, batchv1.JobComplete, tc.termination)
			require.True(t, reconciler.tick(t.Context(), true))
			runs, err := store.List(t.Context())
			require.NoError(t, err)
			require.Len(t, runs, 1)
			require.Equal(t, taskrun.StateRunning, runs[0].State)

			if tc.name == "expired" {
				jobs := k8s.BatchV1().Jobs("test-ns")
				job, err := jobs.Get(t.Context(), runs[0].JobName, metav1.GetOptions{})
				require.NoError(t, err)
				job.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-2 * time.Minute))
				_, err = jobs.UpdateStatus(t.Context(), job, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			require.True(t, reconciler.tick(t.Context(), true))
			run, err := store.Get(t.Context(), runs[0].ID)
			require.NoError(t, err)
			assert.Equal(t, taskrun.StateFailed, run.State)
			require.NotNil(t, run.Result)
			assert.Equal(t, tc.wantSummary, run.Result.Summary)
			if tc.name != "expired" {
				assert.InDelta(t, 0.05, run.Result.CostEstimateUSD, 0.0001)
				require.NotNil(t, run.Result.TokenUsage)
				assert.Equal(t, 120, run.Result.TokenUsage.InputTokens)
				assert.Equal(t, 45, run.Result.TokenUsage.OutputTokens)
			}
			if tc.name == "structured" {
				assert.JSONEq(t, structured, string(run.Result.RawStructured))
				assert.Empty(t, run.Result.RawResult)
			} else {
				assert.JSONEq(t, fallback, string(run.Result.RawResult))
				assert.Empty(t, run.Result.RawStructured)
			}
			assert.EqualValues(t, 2, resultReads.Load())
			assert.True(t, boundedRead.Load(), "terminal log request must have a read deadline")
		})
	}
}

func TestShadowClaudeUsesStructuredResultAfterLogRetryWindow(t *testing.T) {
	const logLine = `{"type":"result","total_cost_usd":0.05,"structured_output":{"success":true,"summary":"checks passed"}}` + "\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(logLine)+1))
		_, _ = io.WriteString(w, logLine)
	}))
	defer server.Close()
	store := newShadowTestStore(t)
	k8s := fake.NewSimpleClientset()
	logClient := kubernetes.NewForConfigOrDie(&rest.Config{Host: server.URL})
	reconciler := newShadowTestReconciler(newMockTicketing(nil), store, k8s,
		WithEngine(&mockEngine{name: "claude-code"}), WithK8sClient(shadowLogClient{k8s, logClient}))
	defer reconciler.stopEarly()
	reconciler.config.Engines.Default = "claude-code"

	require.NoError(t, reconciler.ProcessTicket(t.Context(), ticketing.Ticket{
		ID: "42", Title: "Read logs", RepoURL: "https://github.com/org/repo",
	}))
	setShadowJobOutcome(t, k8s, batchv1.JobComplete, "")
	require.True(t, reconciler.tick(t.Context(), true))
	runs, err := store.List(t.Context())
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.Equal(t, taskrun.StateRunning, runs[0].State)

	jobs := k8s.BatchV1().Jobs("test-ns")
	job, err := jobs.Get(t.Context(), runs[0].JobName, metav1.GetOptions{})
	require.NoError(t, err)
	job.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-2 * shadowLogRetryWindow))
	_, err = jobs.UpdateStatus(t.Context(), job, metav1.UpdateOptions{})
	require.NoError(t, err)

	require.True(t, reconciler.tick(t.Context(), true))
	run, err := store.Get(t.Context(), runs[0].ID)
	require.NoError(t, err)
	require.Equal(t, taskrun.StateSucceeded, run.State)
	require.NotNil(t, run.Result)
	assert.Equal(t, "checks passed", run.Result.Summary)
	assert.InDelta(t, 0.05, run.CostUSD, 0.0001)
}

type shadowLogClient struct {
	kubernetes.Interface
	logs kubernetes.Interface
}

func (c shadowLogClient) CoreV1() coreclient.CoreV1Interface {
	return shadowCoreClient{c.Interface.CoreV1(), c.logs.CoreV1()}
}

type shadowCoreClient struct {
	coreclient.CoreV1Interface
	logs coreclient.CoreV1Interface
}

func (c shadowCoreClient) Pods(namespace string) coreclient.PodInterface {
	return shadowPodClient{c.CoreV1Interface.Pods(namespace), c.logs.Pods(namespace)}
}

type shadowPodClient struct {
	coreclient.PodInterface
	logs coreclient.PodInterface
}

func (c shadowPodClient) GetLogs(name string, opts *v1.PodLogOptions) *rest.Request {
	return c.logs.GetLogs(name, opts)
}

type shadowDeadlineTransport struct {
	http.RoundTripper
	bounded  *atomic.Bool
	failRead bool
}

func (t shadowDeadlineTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Query().Get("follow") != "true" {
		deadline, ok := request.Context().Deadline()
		t.bounded.Store(ok && time.Until(deadline) <= shadowLogReadTimeout)
		response, err := t.RoundTripper.RoundTrip(request)
		if err == nil && response.StatusCode == http.StatusOK && t.failRead {
			_ = response.Body.Close()
			response.Body = io.NopCloser(iotest.ErrReader(context.DeadlineExceeded))
		}
		return response, err
	}
	return t.RoundTripper.RoundTrip(request)
}
