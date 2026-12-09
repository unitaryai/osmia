package webhook

// This file serves the review task endpoint: an external system submits a
// task asking for a read-only review of a repository at a given ref, and
// gets the result at a callback URL once the run ends. Unlike the other
// routes on this server it is not a webhook from a ticketing source, and no
// ticketing backend is involved. See docs/api/review-tasks.md.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"time"
)

// ReviewTasksPath is the route review tasks are submitted to.
const ReviewTasksPath = "/api/v1/review-tasks"

// maxReviewTaskBodyBytes bounds a review task request body.
const maxReviewTaskBodyBytes = 1 << 20

// atCapacityRetryAfterSeconds is the Retry-After sent with a 429 answer.
const atCapacityRetryAfterSeconds = 60

// notReadyRetryAfterSeconds is the Retry-After sent with a 503
// answer while the controller is still recovering running jobs.
const notReadyRetryAfterSeconds = 30

// Errors a ReviewTaskHandler wraps to choose the HTTP status of its answer.
// The wrapping error's message is sent to the caller, so it must never
// carry a secret or a callback URL.
var (
	// ErrReviewTaskInvalid marks a review task that can never be accepted
	// as sent. It is answered with 400.
	ErrReviewTaskInvalid = errors.New("invalid review task")
	// ErrReviewTaskAtCapacity marks a review task refused because the
	// controller is running as many jobs as it may. It is answered with 429
	// and a Retry-After header.
	ErrReviewTaskAtCapacity = errors.New("at the concurrent job limit")

	// ErrReviewTaskNotReady marks a review task refused because the
	// controller has not finished recovering the jobs a previous process
	// left running, so it cannot yet tell whether it has capacity. It is
	// answered with 503 and a Retry-After header.
	ErrReviewTaskNotReady = errors.New("the controller is still starting up")
)

// ReviewTaskRequest is a review task as submitted. Its fields have passed
// the endpoint's own checks; the handler applies the checks that need the
// controller's configuration.
type ReviewTaskRequest struct {
	// RequestID is the caller's idempotency key.
	RequestID string
	// RepoURL is the https URL of the repository to review.
	RepoURL string
	// CheckoutRef is the commit or ref to review.
	CheckoutRef string
	// BaseRef, when set, is the full commit ID the change is based on; the
	// agent gets the diff from it to CheckoutRef. Empty means no diff.
	BaseRef string
	// Title is a short title for the task. May be empty.
	Title string
	// Prompt holds the review instructions.
	Prompt string
	// Engine is the engine asked for. Empty means the configured default.
	Engine string
	// Model is the model asked for. Empty means the engine's default.
	Model string
	// ContextRepos are other repositories, or parts of them, to give the
	// agent to read alongside the one under review.
	ContextRepos []ReviewContextRepo
	// CallbackURL is where the run's result is sent.
	CallbackURL string
	// Labels are the task's labels.
	Labels []string
}

// ReviewTaskResult is what a ReviewTaskHandler did with a review task.
type ReviewTaskResult struct {
	// TaskRunID identifies the run started for the task, or the run
	// already working on it when Duplicate is set.
	TaskRunID string
	// Duplicate reports that a run for the same request ID was still in
	// progress, so no new run was started.
	Duplicate bool
}

// ReviewTaskHandler starts runs for review tasks. Errors wrapping
// ErrReviewTaskInvalid or ErrReviewTaskAtCapacity are answered with 400 or
// 429; any other error with 500.
type ReviewTaskHandler interface {
	SubmitReviewTask(ctx context.Context, req ReviewTaskRequest) (ReviewTaskResult, error)
}

// ReviewTaskConfig configures the review task endpoint.
type ReviewTaskConfig struct {
	// Secret is the HMAC key requests are signed with. Must not be empty.
	Secret []byte
	// ReplayWindow is how far, in either direction, a request's signed
	// timestamp may be from the server's clock. Must be positive.
	ReplayWindow time.Duration
	// Handler starts runs for accepted review tasks. Must not be nil.
	Handler ReviewTaskHandler
	// Canceller cancels the runs of review tasks their submitter no longer
	// needs. Must not be nil.
	Canceller ReviewTaskCanceller

	// now returns the current time; tests replace it.
	now func() time.Time
}

// reviewTaskResponse is the body of a 200 or 202 answer.
type reviewTaskResponse struct {
	TaskRunID string `json:"task_run_id"`
	Status    string `json:"status"`
}

// errorResponse is the body of every error answer.
type errorResponse struct {
	Error string `json:"error"`
}

// WithReviewTasks registers the review task endpoint. Without this option
// the endpoint does not exist and answers 404.
func WithReviewTasks(cfg ReviewTaskConfig) Option {
	return func(s *Server) error {
		if len(cfg.Secret) == 0 {
			return fmt.Errorf("review tasks: signing secret is empty")
		}
		if cfg.ReplayWindow <= 0 {
			return fmt.Errorf("review tasks: replay window must be positive")
		}
		if cfg.Handler == nil {
			return fmt.Errorf("review tasks: handler is nil")
		}
		if cfg.Canceller == nil {
			return fmt.Errorf("review tasks: canceller is nil")
		}
		if cfg.now == nil {
			cfg.now = time.Now
		}
		s.reviewTasks = &cfg
		return nil
	}
}

// handleReviewTask authenticates, checks and hands on a review task. The
// body is read once, within its size limit, because the signature covers it
// byte for byte.
func (s *Server) handleReviewTask(w http.ResponseWriter, r *http.Request) {
	cfg := s.reviewTasks

	body, err := readLimitedBody(w, r, maxReviewTaskBodyBytes)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body exceeds %d bytes", maxReviewTaskBodyBytes))
			return
		}
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}

	if err := verifyReviewTaskSignature(cfg.Secret, r.Header, body, cfg.now(), cfg.ReplayWindow); err != nil {
		s.logger.Warn("review task rejected: authentication failed", slog.String("reason", err.Error()))
		writeJSONError(w, http.StatusUnauthorized, err.Error())
		return
	}

	if !isJSONContentType(r.Header.Get("Content-Type")) {
		writeJSONError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}

	req, err := parseReviewTaskRequest(body)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	result, err := cfg.Handler.SubmitReviewTask(r.Context(), req)
	if err != nil {
		s.writeReviewTaskError(w, req.RequestID, err)
		return
	}

	if result.Duplicate {
		s.logger.Info("review task already in progress",
			slog.String("request_id", req.RequestID),
			slog.String("task_run_id", result.TaskRunID))
		writeJSON(w, http.StatusOK, reviewTaskResponse{TaskRunID: result.TaskRunID, Status: "duplicate"})
		return
	}
	s.logger.Info("review task accepted",
		slog.String("request_id", req.RequestID),
		slog.String("task_run_id", result.TaskRunID))
	writeJSON(w, http.StatusAccepted, reviewTaskResponse{TaskRunID: result.TaskRunID, Status: "accepted"})
}

// writeReviewTaskError answers a review task the handler refused or failed
// to start. Only refusals carry the handler's message; an internal failure
// is logged and answered with a generic message.
func (s *Server) writeReviewTaskError(w http.ResponseWriter, requestID string, err error) {
	switch {
	case errors.Is(err, ErrReviewTaskInvalid):
		s.logger.Info("review task rejected",
			slog.String("request_id", requestID),
			slog.String("reason", err.Error()))
		writeJSONError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrReviewTaskAtCapacity):
		s.logger.Info("review task refused: at the concurrent job limit",
			slog.String("request_id", requestID))
		w.Header().Set("Retry-After", strconv.Itoa(atCapacityRetryAfterSeconds))
		writeJSONError(w, http.StatusTooManyRequests, err.Error())
	case errors.Is(err, ErrReviewTaskNotReady):
		s.logger.Info("review task refused: controller still recovering running jobs",
			slog.String("request_id", requestID))
		w.Header().Set("Retry-After", strconv.Itoa(notReadyRetryAfterSeconds))
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
	default:
		s.logger.Error("failed to start review task",
			slog.String("request_id", requestID),
			slog.String("error", err.Error()))
		writeJSONError(w, http.StatusInternalServerError, "internal error")
	}
}

// readLimitedBody reads the request body, failing with an
// *http.MaxBytesError once it passes limit bytes.
func readLimitedBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	return io.ReadAll(r.Body)
}

// isJSONContentType reports whether value names application/json, with any
// parameters.
func isJSONContentType(value string) bool {
	mediaType, _, err := mime.ParseMediaType(value)
	return err == nil && mediaType == "application/json"
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// The status line is already sent, so a failed write has no one to
	// report to.
	_ = json.NewEncoder(w).Encode(body)
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, errorResponse{Error: message})
}
