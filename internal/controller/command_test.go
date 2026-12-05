package controller

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	restfake "k8s.io/client-go/rest/fake"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
)

func TestCommandJobCompletion(t *testing.T) {
	const success = `{"type":"result","success":true,"summary":"checked","branch_name":"tool/check","merge_request_url":"https://gitlab.com/team/repo/-/merge_requests/42"}`
	const missingResult = "command did not emit a valid final result"
	tests := []struct {
		name       string
		log        string
		wantReason string
		legacy     bool
		jobFailed  bool
	}{
		{name: "missing result", log: "{\"type\":\"system\"}\n", wantReason: missingResult},
		{name: "invalid result", log: `{"type":"result","success":true,"summary":null}`, wantReason: missingResult},
		{name: "result followed by output", log: success + "\n{\"type\":\"system\"}\n", wantReason: missingResult},
		{name: "reported failure", log: `{"type":"result","success":false,"summary":"check failed"}`, wantReason: "agent reported failure: check failed"},
		{name: "reported failure with non-zero exit", log: `{"type":"result","success":false,"summary":"check failed"}`, wantReason: "agent reported failure: check failed", jobFailed: true},
		{name: "successful result", log: "{\"type\":\"system\"}\n" + success + "\n"},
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
			r.startStreamReader(ctx, tr)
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
