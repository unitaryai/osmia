package webhook

// This file serves cancellation of review tasks: the submitter of a review
// task that it no longer needs, for example because a newer push superseded
// the commit under review, asks Osmia to stop the task's run so it costs
// nothing more. See docs/api/review-tasks.md.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
)

// ReviewTaskPathPattern is the route pattern a single review task is
// addressed at, by its request ID.
const ReviewTaskPathPattern = ReviewTasksPath + "/{" + reviewTaskPathRequestID + "}"

// reviewTaskPathRequestID names the request ID wildcard in
// ReviewTaskPathPattern.
const reviewTaskPathRequestID = "request_id"

// maxReviewCancelBodyBytes bounds a cancel request body, which only names
// the task.
const maxReviewCancelBodyBytes = 4 << 10

// maxReviewTaskRunIDLength bounds the task run ID a cancel may name.
const maxReviewTaskRunIDLength = 128

// reviewTaskRunIDPattern is the character set of a task run ID, which is a
// Kubernetes object name.
var reviewTaskRunIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// busyRetryAfterSeconds is the Retry-After sent with a 409 answer.
const busyRetryAfterSeconds = 5

// ErrReviewTaskBusy marks a cancel refused because the task's run is moving
// between attempts, so it cannot be stopped at this moment. It is answered
// with 409 and a Retry-After header.
var ErrReviewTaskBusy = errors.New("the review task's run is between attempts")

// ReviewTaskCancelOutcome is what cancelling a review task found.
type ReviewTaskCancelOutcome string

const (
	// ReviewTaskCancelled reports that a run in progress was stopped.
	ReviewTaskCancelled ReviewTaskCancelOutcome = "cancelled"
	// ReviewTaskAlreadyCancelled reports that an earlier cancel had
	// already stopped the run.
	ReviewTaskAlreadyCancelled ReviewTaskCancelOutcome = "already_cancelled"
	// ReviewTaskNotRunning reports that no run was in progress for the
	// request ID: it ended, or never existed.
	ReviewTaskNotRunning ReviewTaskCancelOutcome = "not_running"
)

// ReviewTaskCancelResult is what a ReviewTaskCanceller did with a cancel
// request.
type ReviewTaskCancelResult struct {
	// Outcome is what the cancel found.
	Outcome ReviewTaskCancelOutcome
	// TaskRunID identifies the cancelled run. It is empty when Outcome is
	// ReviewTaskNotRunning.
	TaskRunID string
}

// ReviewTaskCancelRequest names the review task, and optionally the run of
// it, to cancel.
type ReviewTaskCancelRequest struct {
	// RequestID is the request ID the task was submitted with.
	RequestID string
	// TaskRunID, when set, is the run to cancel. A cancel naming a run
	// that is not the task's current one does nothing, so a late or
	// retried cancel cannot stop a newer run submitted with the same
	// request ID.
	TaskRunID string
}

// ReviewTaskCanceller cancels the run of a review task. Cancelling is
// idempotent: a task with no run in progress is reported as not running,
// not as an error. Errors wrapping ErrReviewTaskNotReady or
// ErrReviewTaskBusy are answered with 503 or 409; any other error with 500.
type ReviewTaskCanceller interface {
	CancelReviewTask(ctx context.Context, req ReviewTaskCancelRequest) (ReviewTaskCancelResult, error)
}

// reviewTaskCancelBody is the JSON body of a cancel request. It repeats the
// request ID from the path because the signature covers the body only: a
// signature over an empty body would be valid for any task.
type reviewTaskCancelBody struct {
	RequestID string `json:"request_id"`
	TaskRunID string `json:"task_run_id"`
}

// reviewTaskCancelResponse is the body of a 200 answer to a cancel.
type reviewTaskCancelResponse struct {
	RequestID string `json:"request_id"`
	TaskRunID string `json:"task_run_id,omitempty"`
	Status    string `json:"status"`
}

// handleReviewTaskCancel authenticates a cancel request exactly as a
// submission is authenticated, checks that its body names the task in its
// path, and hands it on.
func (s *Server) handleReviewTaskCancel(w http.ResponseWriter, r *http.Request) {
	cfg := s.reviewTasks

	body, err := readLimitedBody(w, r, maxReviewCancelBodyBytes)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body exceeds %d bytes", maxReviewCancelBodyBytes))
			return
		}
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}

	if err := verifyReviewTaskSignature(cfg.Secret, r.Header, body, cfg.now(), cfg.ReplayWindow); err != nil {
		s.logger.Warn("review task cancel rejected: authentication failed", slog.String("reason", err.Error()))
		writeJSONError(w, http.StatusUnauthorized, err.Error())
		return
	}

	if !isJSONContentType(r.Header.Get("Content-Type")) {
		writeJSONError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}

	req, err := parseReviewTaskCancel(body, r.PathValue(reviewTaskPathRequestID))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	result, err := cfg.Canceller.CancelReviewTask(r.Context(), req)
	if err != nil {
		s.writeReviewTaskCancelError(w, req.RequestID, err)
		return
	}

	s.logger.Info("review task cancel handled",
		slog.String("request_id", req.RequestID),
		slog.String("task_run_id", result.TaskRunID),
		slog.String("outcome", string(result.Outcome)))
	writeJSON(w, http.StatusOK, reviewTaskCancelResponse{
		RequestID: req.RequestID,
		TaskRunID: result.TaskRunID,
		Status:    string(result.Outcome),
	})
}

// writeReviewTaskCancelError answers a cancel the canceller refused or
// failed to carry out. An internal failure is logged and answered with a
// generic message.
func (s *Server) writeReviewTaskCancelError(w http.ResponseWriter, requestID string, err error) {
	switch {
	case errors.Is(err, ErrReviewTaskNotReady):
		s.logger.Info("review task cancel refused: controller still recovering running jobs",
			slog.String("request_id", requestID))
		w.Header().Set("Retry-After", strconv.Itoa(notReadyRetryAfterSeconds))
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, ErrReviewTaskBusy):
		s.logger.Info("review task cancel refused: run is between attempts",
			slog.String("request_id", requestID))
		w.Header().Set("Retry-After", strconv.Itoa(busyRetryAfterSeconds))
		writeJSONError(w, http.StatusConflict, err.Error())
	default:
		s.logger.Error("failed to cancel review task",
			slog.String("request_id", requestID),
			slog.String("error", err.Error()))
		writeJSONError(w, http.StatusInternalServerError, "internal error")
	}
}

// parseReviewTaskCancel decodes a cancel body, refusing unknown fields and
// trailing data, and returns the cancel it asks for once its fields are
// valid and its request ID is pathRequestID. Its errors are safe to send to
// the caller.
func parseReviewTaskCancel(body []byte, pathRequestID string) (ReviewTaskCancelRequest, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var b reviewTaskCancelBody
	if err := dec.Decode(&b); err != nil {
		return ReviewTaskCancelRequest{}, fmt.Errorf("request body is not a valid cancel request: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return ReviewTaskCancelRequest{}, fmt.Errorf("request body must hold a single JSON object")
	}
	if err := validateReviewRequestID(b.RequestID); err != nil {
		return ReviewTaskCancelRequest{}, err
	}
	if b.RequestID != pathRequestID {
		return ReviewTaskCancelRequest{}, fmt.Errorf("request_id in the body does not match the request ID in the path")
	}
	if err := validateReviewTaskRunID(b.TaskRunID); err != nil {
		return ReviewTaskCancelRequest{}, err
	}
	return ReviewTaskCancelRequest(b), nil
}

// validateReviewTaskRunID accepts no task run ID, or one in the character
// set of the IDs the endpoint hands out.
func validateReviewTaskRunID(taskRunID string) error {
	if taskRunID == "" {
		return nil
	}
	if len(taskRunID) > maxReviewTaskRunIDLength || !reviewTaskRunIDPattern.MatchString(taskRunID) {
		return fmt.Errorf("task_run_id must be at most %d characters of lowercase letters, digits and '-', starting with a letter or digit", maxReviewTaskRunIDLength)
	}
	return nil
}
