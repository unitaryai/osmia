package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/unitaryai/osmia/internal/callback"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/webhook"
)

// cancel signs a request to cancel the review task with requestID, as its
// submitter would, and sends it to the review task endpoint.
func (h *reviewHarness) cancel(requestID string) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.cancelSignedWith(requestID, reviewSigningSecret)
}

// cancelSignedWith sends a request to cancel the review task with
// requestID, signed with secret.
func (h *reviewHarness) cancelSignedWith(requestID, secret string) *httptest.ResponseRecorder {
	h.t.Helper()
	body, err := json.Marshal(map[string]string{"request_id": requestID})
	require.NoError(h.t, err)
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	req := httptest.NewRequest(http.MethodDelete, webhook.ReviewTasksPath+"/"+requestID, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(callback.TimestampHeader, timestamp)
	req.Header.Set(callback.SignatureHeader, callback.Sign([]byte(secret), timestamp, body))
	rec := httptest.NewRecorder()
	h.server.ServeHTTP(rec, req)
	return rec
}

// cancelAnswer asserts that rec is a 200 and returns its body.
func (h *reviewHarness) cancelAnswer(rec *httptest.ResponseRecorder) map[string]string {
	h.t.Helper()
	require.Equal(h.t, http.StatusOK, rec.Code, rec.Body.String())
	var resp map[string]string
	require.NoError(h.t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return resp
}

// jobExists reports whether the named Job is still in the fake cluster.
func (h *reviewHarness) jobExists(name string) bool {
	h.t.Helper()
	_, err := h.k8s.BatchV1().Jobs("test-ns").Get(context.Background(), name, metav1.GetOptions{})
	return err == nil
}

// TestCancelReviewTaskDeletesJobAndSendsNoCallback cancels a running review
// task and checks its Job is deleted, the run ends as cancelled with no
// retry, no callback is sent, and the stored run says so.
func TestCancelReviewTaskDeletesJobAndSendsNoCallback(t *testing.T) {
	h := newReviewHarness(t, reviewTestConfig())
	tr := h.accepted(h.submit(h.validReviewFields()))
	jobName := tr.JobName
	require.True(t, h.jobExists(jobName))

	resp := h.cancelAnswer(h.cancel("req-1"))

	assert.Equal(t, map[string]string{"request_id": "req-1", "task_run_id": tr.ID, "status": "cancelled"}, resp)
	assert.False(t, h.jobExists(jobName), "cancelling must delete the run's Job")
	assert.Equal(t, taskrun.StateFailed, tr.State)
	assert.True(t, tr.Cancelled)
	assert.True(t, tr.IsTerminal(), "a cancelled run gets no further attempt")

	tickAndWait(h.r)

	assert.Empty(t, h.receiver.received(), "a cancelled run must not call back")
	assert.Len(t, h.engine.tasks, 1, "a cancelled run must not be retried")
	stored, err := h.r.taskRunStore.Get(context.Background(), tr.ID)
	require.NoError(t, err)
	assert.True(t, stored.Cancelled)
	require.NotNil(t, stored.Callback, "the stored run must record that no callback is due, so a restart sends none")
	assert.Equal(t, string(callback.StatusCancelled), stored.Callback.Status)
	assert.Equal(t, taskrun.CallbackNotSent, stored.Callback.Outcome)
}

// TestCancelReviewTaskTwiceSucceeds checks that cancelling an already
// cancelled task succeeds again without doing anything.
func TestCancelReviewTaskTwiceSucceeds(t *testing.T) {
	h := newReviewHarness(t, reviewTestConfig())
	tr := h.accepted(h.submit(h.validReviewFields()))
	h.cancelAnswer(h.cancel("req-1"))

	resp := h.cancelAnswer(h.cancel("req-1"))

	assert.Equal(t, map[string]string{"request_id": "req-1", "task_run_id": tr.ID, "status": "already_cancelled"}, resp)
	tickAndWait(h.r)
	assert.Empty(t, h.receiver.received())
}

// TestCancelReviewTaskWithoutRunInProgressSucceeds checks that cancelling a
// task never submitted, or one whose run has ended, succeeds as not running
// and leaves the ended run's callback alone.
func TestCancelReviewTaskWithoutRunInProgressSucceeds(t *testing.T) {
	t.Run("unknown task", func(t *testing.T) {
		h := newReviewHarness(t, reviewTestConfig())

		resp := h.cancelAnswer(h.cancel("never-submitted"))

		assert.Equal(t, map[string]string{"request_id": "never-submitted", "status": "not_running"}, resp)
	})

	t.Run("finished task", func(t *testing.T) {
		h := newReviewHarness(t, reviewTestConfig())
		tr := h.accepted(h.submit(h.validReviewFields()))
		h.endJob(tr, batchv1.JobComplete)
		tickAndWait(h.r)
		require.Equal(t, taskrun.StateSucceeded, tr.State)

		resp := h.cancelAnswer(h.cancel("req-1"))

		assert.Equal(t, map[string]string{"request_id": "req-1", "status": "not_running"}, resp)
		assert.False(t, tr.Cancelled)
		assert.Equal(t, callback.StatusSucceeded, h.receiver.onlyCallback().payload.Status)
	})
}

// TestCancelReviewTaskBeatsUnhandledCompletion cancels a run whose Job has
// completed but whose completion the controller has not yet handled, and
// checks the cancel wins: no completed callback is sent.
func TestCancelReviewTaskBeatsUnhandledCompletion(t *testing.T) {
	h := newReviewHarness(t, reviewTestConfig())
	tr := h.accepted(h.submit(h.validReviewFields()))
	h.endJob(tr, batchv1.JobComplete)

	resp := h.cancelAnswer(h.cancel("req-1"))
	tickAndWait(h.r)

	assert.Equal(t, "cancelled", resp["status"])
	assert.Equal(t, taskrun.StateFailed, tr.State)
	assert.Empty(t, h.receiver.received(), "a cancelled run must not send its completed callback")
}

// TestCancelReviewTaskRejectsBadSignature checks that an unsigned or
// wrongly signed cancel leaves the run and its Job alone.
func TestCancelReviewTaskRejectsBadSignature(t *testing.T) {
	tests := []struct {
		name string
		send func(h *reviewHarness) *httptest.ResponseRecorder
	}{
		{name: "wrongly signed", send: func(h *reviewHarness) *httptest.ResponseRecorder {
			return h.cancelSignedWith("req-1", "not-the-signing-secret")
		}},
		{name: "unsigned", send: func(h *reviewHarness) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodDelete, webhook.ReviewTasksPath+"/req-1", bytes.NewReader([]byte(`{"request_id":"req-1"}`)))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.server.ServeHTTP(rec, req)
			return rec
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newReviewHarness(t, reviewTestConfig())
			tr := h.accepted(h.submit(h.validReviewFields()))

			rec := tt.send(h)

			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			assert.True(t, h.jobExists(tr.JobName))
			assert.Equal(t, taskrun.StateRunning, tr.State)
			assert.False(t, tr.Cancelled)
		})
	}
}

// TestCancelReviewTaskRefusedWhileAttemptIsHandled checks that a cancel
// arriving while the controller is handling the run's attempt is refused as
// busy and changes nothing.
func TestCancelReviewTaskRefusedWhileAttemptIsHandled(t *testing.T) {
	h := newReviewHarness(t, reviewTestConfig())
	tr := h.accepted(h.submit(h.validReviewFields()))
	require.True(t, h.r.claimJobAttempt(tr, tr.JobName, taskrun.StateRunning))

	rec := h.cancel("req-1")

	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.NotEmpty(t, rec.Header().Get("Retry-After"))
	assert.True(t, h.jobExists(tr.JobName))
	assert.False(t, tr.Cancelled)

	h.r.releaseJobAttempt(tr.ID)
	assert.Equal(t, "cancelled", h.cancelAnswer(h.cancel("req-1"))["status"])
}

// TestCancelReviewTaskRefusedBeforeJobsRecovered checks that a cancel is
// refused until running Jobs are re-adopted, when a running task could look
// unknown.
func TestCancelReviewTaskRefusedBeforeJobsRecovered(t *testing.T) {
	h := newReviewHarness(t, reviewTestConfig())
	h.r.jobsRecovered.Store(false)

	rec := h.cancel("req-1")

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
}

// TestCancelReviewTaskKeepsRunWhenJobDeleteFails checks that a run whose
// Job could not be deleted stays running, so the cancel can be retried.
func TestCancelReviewTaskKeepsRunWhenJobDeleteFails(t *testing.T) {
	h := newReviewHarness(t, reviewTestConfig())
	tr := h.accepted(h.submit(h.validReviewFields()))
	failDeletes := true
	h.k8s.PrependReactor("delete", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failDeletes {
			return true, nil, errors.New("apiserver unavailable")
		}
		return false, nil, nil
	})

	rec := h.cancel("req-1")

	assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	assert.Equal(t, taskrun.StateRunning, tr.State)
	assert.False(t, tr.Cancelled)

	failDeletes = false
	assert.Equal(t, "cancelled", h.cancelAnswer(h.cancel("req-1"))["status"])
	assert.False(t, h.jobExists(tr.JobName))
}
