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
	return h.sendCancel(requestID, map[string]string{"request_id": requestID}, reviewSigningSecret)
}

// cancelRun sends a signed request to cancel the run with taskRunID of the
// review task with requestID.
func (h *reviewHarness) cancelRun(requestID, taskRunID string) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.sendCancel(requestID, map[string]string{"request_id": requestID, "task_run_id": taskRunID}, reviewSigningSecret)
}

// cancelSignedWith sends a request to cancel the review task with
// requestID, signed with secret.
func (h *reviewHarness) cancelSignedWith(requestID, secret string) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.sendCancel(requestID, map[string]string{"request_id": requestID}, secret)
}

// sendCancel signs fields with secret and sends them as a request to cancel
// the review task with requestID.
func (h *reviewHarness) sendCancel(requestID string, fields map[string]string, secret string) *httptest.ResponseRecorder {
	h.t.Helper()
	body, err := json.Marshal(fields)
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

// failingSaveStore is a memory store whose saves fail while failSave
// returns true for the run being saved.
type failingSaveStore struct {
	*taskrun.MemoryStore
	failSave func(tr *taskrun.TaskRun) bool
}

func (s *failingSaveStore) Save(ctx context.Context, tr *taskrun.TaskRun) error {
	if s.failSave(tr) {
		return errors.New("store unavailable")
	}
	return s.MemoryStore.Save(ctx, tr)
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

// TestCancelReviewTaskRetriesAfterJobDeleteFails checks that a cancel whose
// Job delete fails is answered with an error, still stops the run from
// calling back, and finishes when sent again.
func TestCancelReviewTaskRetriesAfterJobDeleteFails(t *testing.T) {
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
	assert.True(t, h.jobExists(tr.JobName))
	assert.Equal(t, taskrun.StateRunning, tr.State)
	stored, err := h.r.taskRunStore.Get(context.Background(), tr.ID)
	require.NoError(t, err)
	assert.True(t, stored.Cancelled, "the cancellation is stored before the Job is deleted")

	failDeletes = false
	assert.Equal(t, "cancelled", h.cancelAnswer(h.cancel("req-1"))["status"])
	assert.False(t, h.jobExists(tr.JobName))
	assert.Equal(t, taskrun.StateFailed, tr.State)
}

// TestCancelReviewTaskLeavesJobWhenCancellationCannotBeStored checks that a
// cancel whose cancellation cannot be stored fails before deleting the Job,
// so a restart could never find the Job gone and the run uncancelled.
func TestCancelReviewTaskLeavesJobWhenCancellationCannotBeStored(t *testing.T) {
	failSaves := false
	store := &failingSaveStore{MemoryStore: taskrun.NewMemoryStore(), failSave: func(*taskrun.TaskRun) bool { return failSaves }}
	h := newReviewHarness(t, reviewTestConfig(), WithTaskRunStore(store))
	tr := h.accepted(h.submit(h.validReviewFields()))
	failSaves = true

	rec := h.cancel("req-1")

	assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	assert.True(t, h.jobExists(tr.JobName))
	assert.Equal(t, taskrun.StateRunning, tr.State)

	failSaves = false
	assert.Equal(t, "cancelled", h.cancelAnswer(h.cancel("req-1"))["status"])
	assert.False(t, h.jobExists(tr.JobName))
}

// TestCancelReviewTaskReportsUnsavedEnd checks that a cancel is not
// acknowledged until the ended run is stored, and that sending it again
// retries the save.
func TestCancelReviewTaskReportsUnsavedEnd(t *testing.T) {
	failEndSave := false
	store := &failingSaveStore{MemoryStore: taskrun.NewMemoryStore(), failSave: func(tr *taskrun.TaskRun) bool {
		return failEndSave && tr.State == taskrun.StateFailed
	}}
	h := newReviewHarness(t, reviewTestConfig(), WithTaskRunStore(store))
	tr := h.accepted(h.submit(h.validReviewFields()))
	failEndSave = true

	rec := h.cancel("req-1")

	assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	assert.False(t, h.jobExists(tr.JobName))
	stored, err := store.Get(context.Background(), tr.ID)
	require.NoError(t, err)
	assert.True(t, stored.Cancelled, "the stored run is cancelled even before its end is saved")
	assert.Equal(t, taskrun.CallbackNotSent, stored.Callback.Outcome)

	failEndSave = false
	assert.Equal(t, "already_cancelled", h.cancelAnswer(h.cancel("req-1"))["status"])
	stored, err = store.Get(context.Background(), tr.ID)
	require.NoError(t, err)
	assert.Equal(t, taskrun.StateFailed, stored.State)
	tickAndWait(h.r)
	assert.Empty(t, h.receiver.received())
}

// TestCancelReviewTaskNamingOtherRunDoesNothing checks that a cancel naming
// an earlier run of a request ID cannot stop a newer run submitted with
// the same request ID.
func TestCancelReviewTaskNamingOtherRunDoesNothing(t *testing.T) {
	h := newReviewHarness(t, reviewTestConfig())
	first := h.accepted(h.submit(h.validReviewFields()))
	require.Equal(t, "cancelled", h.cancelAnswer(h.cancelRun("req-1", first.ID))["status"])
	second := h.accepted(h.submit(h.validReviewFields()))
	require.NotEqual(t, first.ID, second.ID)

	resp := h.cancelAnswer(h.cancelRun("req-1", first.ID))

	assert.Equal(t, "not_running", resp["status"])
	assert.True(t, h.jobExists(second.JobName))
	assert.Equal(t, taskrun.StateRunning, second.State)

	assert.Equal(t, "cancelled", h.cancelAnswer(h.cancelRun("req-1", second.ID))["status"])
	assert.False(t, h.jobExists(second.JobName))
}

// TestWatchdogDeletionWaitsForHeldAttempt checks that the watchdog does not
// delete a Job, or save its copy of the run, while a cancel holds the
// run's attempt.
func TestWatchdogDeletionWaitsForHeldAttempt(t *testing.T) {
	h := newReviewHarness(t, reviewTestConfig())
	tr := h.accepted(h.submit(h.validReviewFields()))
	h.r.requestWatchdogTermination(tr, tr.JobName, "no progress")
	require.True(t, h.r.claimJobAttempt(tr, tr.JobName, taskrun.StateRunning))

	h.r.checkJobStatus(context.Background(), tr)

	assert.True(t, h.jobExists(tr.JobName), "the watchdog must wait for the attempt to be released")
	h.r.releaseJobAttempt(tr.ID)
	h.r.checkJobStatus(context.Background(), tr)
	assert.False(t, h.jobExists(tr.JobName))
}
