package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/internal/callback"
)

const reviewTestSecret = "review-test-secret"

// fakeReviewTaskHandler records the review tasks it is given and answers
// with result and err, and the cancels it is given and answers with
// cancelResult and cancelErr.
type fakeReviewTaskHandler struct {
	result ReviewTaskResult
	err    error
	got    []ReviewTaskRequest

	cancelResult ReviewTaskCancelResult
	cancelErr    error
	cancelled    []ReviewTaskCancelRequest
}

func (h *fakeReviewTaskHandler) SubmitReviewTask(_ context.Context, req ReviewTaskRequest) (ReviewTaskResult, error) {
	h.got = append(h.got, req)
	return h.result, h.err
}

func (h *fakeReviewTaskHandler) CancelReviewTask(_ context.Context, req ReviewTaskCancelRequest) (ReviewTaskCancelResult, error) {
	h.cancelled = append(h.cancelled, req)
	return h.cancelResult, h.cancelErr
}

// reviewTestClock is the time the test server believes it is.
var reviewTestClock = time.Unix(1_700_000_000, 0)

func newReviewTaskServer(t *testing.T, handler *fakeReviewTaskHandler) *Server {
	t.Helper()
	cfg := ReviewTaskConfig{
		Secret:       []byte(reviewTestSecret),
		ReplayWindow: 5 * time.Minute,
		Handler:      handler,
		Canceller:    handler,
		now:          func() time.Time { return reviewTestClock },
	}
	srv, err := NewServer(testLogger(), &mockEventHandler{}, WithReviewTasks(cfg))
	require.NoError(t, err)
	return srv
}

// signedReviewRequest returns a review task request for body, signed with
// the test secret at the test clock.
func signedReviewRequest(body []byte) *http.Request {
	timestamp := strconv.FormatInt(reviewTestClock.Unix(), 10)
	req := httptest.NewRequest(http.MethodPost, ReviewTasksPath, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(callback.TimestampHeader, timestamp)
	req.Header.Set(callback.SignatureHeader, callback.Sign([]byte(reviewTestSecret), timestamp, body))
	return req
}

func serveReview(srv *Server, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func decodeJSONBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]string {
	t.Helper()
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	var got map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	return got
}

func TestReviewTaskEndpointAcceptsSignedTask(t *testing.T) {
	handler := &fakeReviewTaskHandler{result: ReviewTaskResult{TaskRunID: "tr-review-1"}}
	srv := newReviewTaskServer(t, handler)

	rec := serveReview(srv, signedReviewRequest(reviewTaskJSON(t, validReviewTaskFields())))

	assert.Equal(t, http.StatusAccepted, rec.Code)
	assert.Equal(t, map[string]string{"task_run_id": "tr-review-1", "status": "accepted"}, decodeJSONBody(t, rec))
	require.Len(t, handler.got, 1)
	assert.Equal(t, "req-1", handler.got[0].RequestID)
	assert.Equal(t, "Review this change for security problems.", handler.got[0].Prompt)
}

func TestReviewTaskEndpointAnswersDuplicate(t *testing.T) {
	handler := &fakeReviewTaskHandler{result: ReviewTaskResult{TaskRunID: "tr-review-1", Duplicate: true}}
	srv := newReviewTaskServer(t, handler)

	rec := serveReview(srv, signedReviewRequest(reviewTaskJSON(t, validReviewTaskFields())))

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, map[string]string{"task_run_id": "tr-review-1", "status": "duplicate"}, decodeJSONBody(t, rec))
}

func TestReviewTaskEndpointRejectsUnauthenticatedRequests(t *testing.T) {
	body := reviewTaskJSON(t, validReviewTaskFields())
	tests := []struct {
		name   string
		mutate func(*http.Request)
	}{
		{name: "no signature", mutate: func(r *http.Request) { r.Header.Del(callback.SignatureHeader) }},
		{name: "no timestamp", mutate: func(r *http.Request) { r.Header.Del(callback.TimestampHeader) }},
		{name: "wrong secret", mutate: func(r *http.Request) {
			r.Header.Set(callback.SignatureHeader, callback.Sign([]byte("wrong"), r.Header.Get(callback.TimestampHeader), body))
		}},
		{name: "stale timestamp", mutate: func(r *http.Request) {
			stale := strconv.FormatInt(reviewTestClock.Add(-10*time.Minute).Unix(), 10)
			r.Header.Set(callback.TimestampHeader, stale)
			r.Header.Set(callback.SignatureHeader, callback.Sign([]byte(reviewTestSecret), stale, body))
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := &fakeReviewTaskHandler{}
			srv := newReviewTaskServer(t, handler)
			req := signedReviewRequest(body)
			tt.mutate(req)
			signature := req.Header.Get(callback.SignatureHeader)

			rec := serveReview(srv, req)

			assert.Equal(t, http.StatusUnauthorized, rec.Code)
			assert.NotEmpty(t, decodeJSONBody(t, rec)["error"])
			if signature != "" {
				assert.NotContains(t, rec.Body.String(), signature, "the answer must not echo the signature")
			}
			assert.NotContains(t, rec.Body.String(), reviewTestSecret)
			assert.Empty(t, handler.got, "an unauthenticated task must not reach the handler")
		})
	}
}

func TestReviewTaskEndpointRejectsOversizedBody(t *testing.T) {
	handler := &fakeReviewTaskHandler{}
	srv := newReviewTaskServer(t, handler)
	fields := validReviewTaskFields()
	fields["prompt"] = strings.Repeat("p", maxReviewTaskBodyBytes)

	rec := serveReview(srv, signedReviewRequest(reviewTaskJSON(t, fields)))

	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	assert.Contains(t, decodeJSONBody(t, rec)["error"], "request body exceeds")
	assert.Empty(t, handler.got)
}

func TestReviewTaskEndpointRejectsNonJSONContentType(t *testing.T) {
	handler := &fakeReviewTaskHandler{}
	srv := newReviewTaskServer(t, handler)
	req := signedReviewRequest(reviewTaskJSON(t, validReviewTaskFields()))
	req.Header.Set("Content-Type", "text/plain")

	rec := serveReview(srv, req)

	assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)
	assert.Empty(t, handler.got)
}

func TestReviewTaskEndpointAcceptsJSONContentTypeWithCharset(t *testing.T) {
	handler := &fakeReviewTaskHandler{result: ReviewTaskResult{TaskRunID: "tr-review-1"}}
	srv := newReviewTaskServer(t, handler)
	req := signedReviewRequest(reviewTaskJSON(t, validReviewTaskFields()))
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	rec := serveReview(srv, req)

	assert.Equal(t, http.StatusAccepted, rec.Code)
}

func TestReviewTaskEndpointRejectsInvalidBody(t *testing.T) {
	handler := &fakeReviewTaskHandler{}
	srv := newReviewTaskServer(t, handler)
	fields := validReviewTaskFields()
	delete(fields, "prompt")

	rec := serveReview(srv, signedReviewRequest(reviewTaskJSON(t, fields)))

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "prompt is required", decodeJSONBody(t, rec)["error"])
	assert.Empty(t, handler.got)
}

func TestReviewTaskEndpointMapsHandlerErrors(t *testing.T) {
	tests := []struct {
		name           string
		err            error
		wantStatus     int
		wantError      string
		wantRetryAfter string
	}{
		{
			name:       "invalid task",
			err:        fmt.Errorf("%w: engine %q is not in review_tasks.allowed_engines", ErrReviewTaskInvalid, "codex"),
			wantStatus: http.StatusBadRequest,
			wantError:  `invalid review task: engine "codex" is not in review_tasks.allowed_engines`,
		},
		{
			name:           "at capacity",
			err:            ErrReviewTaskAtCapacity,
			wantStatus:     http.StatusTooManyRequests,
			wantError:      "at the concurrent job limit",
			wantRetryAfter: "60",
		},
		{
			name:       "internal failure",
			err:        errors.New("creating k8s job: api server unavailable"),
			wantStatus: http.StatusInternalServerError,
			wantError:  "internal error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newReviewTaskServer(t, &fakeReviewTaskHandler{err: tt.err})

			rec := serveReview(srv, signedReviewRequest(reviewTaskJSON(t, validReviewTaskFields())))

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantError, decodeJSONBody(t, rec)["error"])
			assert.Equal(t, tt.wantRetryAfter, rec.Header().Get("Retry-After"))
		})
	}
}

func TestReviewTaskEndpointAbsentWhenNotConfigured(t *testing.T) {
	srv, err := NewServer(testLogger(), &mockEventHandler{})
	require.NoError(t, err)

	rec := serveReview(srv, signedReviewRequest(reviewTaskJSON(t, validReviewTaskFields())))

	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestWithReviewTasksRejectsIncompleteConfig(t *testing.T) {
	handler := &fakeReviewTaskHandler{}
	tests := []struct {
		name    string
		cfg     ReviewTaskConfig
		wantErr string
	}{
		{name: "no secret", cfg: ReviewTaskConfig{ReplayWindow: time.Minute, Handler: handler, Canceller: handler}, wantErr: "signing secret is empty"},
		{name: "no replay window", cfg: ReviewTaskConfig{Secret: []byte("s"), Handler: handler, Canceller: handler}, wantErr: "replay window must be positive"},
		{name: "no handler", cfg: ReviewTaskConfig{Secret: []byte("s"), ReplayWindow: time.Minute, Canceller: handler}, wantErr: "handler is nil"},
		{name: "no canceller", cfg: ReviewTaskConfig{Secret: []byte("s"), ReplayWindow: time.Minute, Handler: handler}, wantErr: "canceller is nil"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewServer(testLogger(), &mockEventHandler{}, WithReviewTasks(tt.cfg))

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}
