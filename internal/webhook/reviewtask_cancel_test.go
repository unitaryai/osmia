package webhook

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/internal/callback"
)

// cancelBody is the body of a request to cancel the task with requestID.
func cancelBody(requestID string) []byte {
	return []byte(fmt.Sprintf(`{"request_id":%q}`, requestID))
}

// signedCancelRequest returns a request to cancel the task at pathID with
// body, signed with secret at the test clock.
func signedCancelRequest(pathID string, body []byte, secret string) *http.Request {
	timestamp := strconv.FormatInt(reviewTestClock.Unix(), 10)
	req := httptest.NewRequest(http.MethodDelete, ReviewTasksPath+"/"+pathID, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(callback.TimestampHeader, timestamp)
	req.Header.Set(callback.SignatureHeader, callback.Sign([]byte(secret), timestamp, body))
	return req
}

func TestReviewTaskCancelAnswersWithOutcome(t *testing.T) {
	tests := []struct {
		name   string
		result ReviewTaskCancelResult
		want   map[string]string
	}{
		{
			name:   "cancelled",
			result: ReviewTaskCancelResult{Outcome: ReviewTaskCancelled, TaskRunID: "tr-review-1"},
			want:   map[string]string{"request_id": "req-1", "task_run_id": "tr-review-1", "status": "cancelled"},
		},
		{
			name:   "already cancelled",
			result: ReviewTaskCancelResult{Outcome: ReviewTaskAlreadyCancelled, TaskRunID: "tr-review-1"},
			want:   map[string]string{"request_id": "req-1", "task_run_id": "tr-review-1", "status": "already_cancelled"},
		},
		{
			name:   "not running",
			result: ReviewTaskCancelResult{Outcome: ReviewTaskNotRunning},
			want:   map[string]string{"request_id": "req-1", "status": "not_running"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := &fakeReviewTaskHandler{cancelResult: tt.result}
			srv := newReviewTaskServer(t, handler)

			rec := serveReview(srv, signedCancelRequest("req-1", cancelBody("req-1"), reviewTestSecret))

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, tt.want, decodeJSONBody(t, rec))
			assert.Equal(t, []ReviewTaskCancelRequest{{RequestID: "req-1"}}, handler.cancelled)
		})
	}
}

func TestReviewTaskCancelRejectsBadSignature(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*http.Request)
	}{
		{name: "unsigned", mutate: func(req *http.Request) {
			req.Header.Del(callback.SignatureHeader)
			req.Header.Del(callback.TimestampHeader)
		}},
		{name: "no signature", mutate: func(req *http.Request) { req.Header.Del(callback.SignatureHeader) }},
		{name: "signed with another secret", mutate: func(req *http.Request) {
			timestamp := req.Header.Get(callback.TimestampHeader)
			req.Header.Set(callback.SignatureHeader, callback.Sign([]byte("wrong-secret"), timestamp, cancelBody("req-1")))
		}},
		{name: "signature for another task", mutate: func(req *http.Request) {
			timestamp := req.Header.Get(callback.TimestampHeader)
			req.Header.Set(callback.SignatureHeader, callback.Sign([]byte(reviewTestSecret), timestamp, cancelBody("req-2")))
		}},
		{name: "stale timestamp", mutate: func(req *http.Request) {
			timestamp := strconv.FormatInt(reviewTestClock.Unix()-3600, 10)
			req.Header.Set(callback.TimestampHeader, timestamp)
			req.Header.Set(callback.SignatureHeader, callback.Sign([]byte(reviewTestSecret), timestamp, cancelBody("req-1")))
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := &fakeReviewTaskHandler{}
			srv := newReviewTaskServer(t, handler)
			req := signedCancelRequest("req-1", cancelBody("req-1"), reviewTestSecret)
			tt.mutate(req)

			rec := serveReview(srv, req)

			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			assert.Empty(t, handler.cancelled, "an unauthenticated cancel must not reach the canceller")
		})
	}
}

func TestReviewTaskCancelRejectsBadBody(t *testing.T) {
	tests := []struct {
		name    string
		pathID  string
		body    []byte
		wantErr string
	}{
		{name: "body names another task", pathID: "req-1", body: cancelBody("req-2"), wantErr: "does not match"},
		{name: "empty body", pathID: "req-1", body: []byte(``), wantErr: "not a valid cancel request"},
		{name: "unknown field", pathID: "req-1", body: []byte(`{"request_id":"req-1","force":true}`), wantErr: "unknown field"},
		{name: "trailing data", pathID: "req-1", body: []byte(`{"request_id":"req-1"}{}`), wantErr: "single JSON object"},
		{name: "invalid request ID", pathID: "-req", body: cancelBody("-req"), wantErr: "request_id must be"},
		{name: "a submission body", pathID: "req-1", body: reviewTaskJSON(t, validReviewTaskFields()), wantErr: "unknown field"},
		{name: "invalid task run ID", pathID: "req-1", body: []byte(`{"request_id":"req-1","task_run_id":"TR 1"}`), wantErr: "task_run_id must be"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := &fakeReviewTaskHandler{}
			srv := newReviewTaskServer(t, handler)

			rec := serveReview(srv, signedCancelRequest(tt.pathID, tt.body, reviewTestSecret))

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Contains(t, decodeJSONBody(t, rec)["error"], tt.wantErr)
			assert.Empty(t, handler.cancelled)
		})
	}
}

func TestReviewTaskCancelPassesTaskRunID(t *testing.T) {
	handler := &fakeReviewTaskHandler{cancelResult: ReviewTaskCancelResult{Outcome: ReviewTaskNotRunning}}
	srv := newReviewTaskServer(t, handler)
	body := []byte(`{"request_id":"req-1","task_run_id":"tr-review-0123456789ab-1"}`)

	rec := serveReview(srv, signedCancelRequest("req-1", body, reviewTestSecret))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []ReviewTaskCancelRequest{{RequestID: "req-1", TaskRunID: "tr-review-0123456789ab-1"}}, handler.cancelled)
}

func TestReviewTaskCancelRejectsNonJSONContentType(t *testing.T) {
	handler := &fakeReviewTaskHandler{}
	srv := newReviewTaskServer(t, handler)
	req := signedCancelRequest("req-1", cancelBody("req-1"), reviewTestSecret)
	req.Header.Set("Content-Type", "text/plain")

	rec := serveReview(srv, req)

	assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)
	assert.Empty(t, handler.cancelled)
}

func TestReviewTaskCancelRejectsOversizedBody(t *testing.T) {
	handler := &fakeReviewTaskHandler{}
	srv := newReviewTaskServer(t, handler)
	body := bytes.Repeat([]byte(" "), maxReviewCancelBodyBytes+1)

	rec := serveReview(srv, signedCancelRequest("req-1", body, reviewTestSecret))

	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	assert.Empty(t, handler.cancelled)
}

func TestReviewTaskCancelMapsCancellerErrors(t *testing.T) {
	tests := []struct {
		name           string
		err            error
		wantStatus     int
		wantRetryAfter string
		wantError      string
	}{
		{name: "not ready", err: ErrReviewTaskNotReady, wantStatus: http.StatusServiceUnavailable, wantRetryAfter: "30", wantError: ErrReviewTaskNotReady.Error()},
		{name: "busy", err: ErrReviewTaskBusy, wantStatus: http.StatusConflict, wantRetryAfter: "5", wantError: ErrReviewTaskBusy.Error()},
		{name: "internal", err: errors.New("deleting job: connection refused"), wantStatus: http.StatusInternalServerError, wantError: "internal error"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newReviewTaskServer(t, &fakeReviewTaskHandler{cancelErr: tt.err})

			rec := serveReview(srv, signedCancelRequest("req-1", cancelBody("req-1"), reviewTestSecret))

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantRetryAfter, rec.Header().Get("Retry-After"))
			assert.Equal(t, tt.wantError, decodeJSONBody(t, rec)["error"])
		})
	}
}

func TestReviewTaskCancelAbsentWhenNotConfigured(t *testing.T) {
	srv, err := NewServer(testLogger(), &mockEventHandler{})
	require.NoError(t, err)

	rec := serveReview(srv, signedCancelRequest("req-1", cancelBody("req-1"), reviewTestSecret))

	assert.Equal(t, http.StatusNotFound, rec.Code)
}
