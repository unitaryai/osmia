// Package callback sends the result of a run that has ended to the callback
// URL the run's task carried: a JSON payload with the run's identity, final
// status, the agent's structured output and its usage, signed with
// HMAC-SHA256 under a shared secret. The payload and signature are
// documented in docs/api/callbacks.md.
//
// The package only builds, checks and delivers callbacks. Deciding when a
// run has ended, and making sure each run calls back once, is the
// controller's job.
package callback

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/usecase"
	"github.com/unitaryai/osmia/pkg/engine"
)

// Defaults for the zero values of Config.
const (
	DefaultRequestTimeout   = 10 * time.Second
	DefaultMaxAttempts      = 5
	DefaultInitialBackoff   = time.Second
	DefaultMaxBackoff       = 30 * time.Second
	DefaultMaxFindingsBytes = 1 << 20
)

// Config configures a Handler. Zero values take the defaults above, except
// Secret and AllowedHosts: with no secret or no allowed host, every callback
// is refused.
type Config struct {
	// Secret is the HMAC key callbacks are signed with.
	Secret []byte
	// AllowedHosts are the only hosts callbacks may be sent to.
	AllowedHosts []string
	// AllowInsecureHTTP allows http callback URLs, for local testing.
	AllowInsecureHTTP bool
	// RequestTimeout bounds each request.
	RequestTimeout time.Duration
	// Retry bounds the attempts made for one callback.
	Retry RetryPolicy
	// MaxFindingsBytes is the largest structured output sent as findings.
	MaxFindingsBytes int
}

// Handler is the use-case result handler for runs that carry a callback
// URL: whether the run succeeded or failed, it sends the run's result there.
type Handler struct {
	sender           *Sender
	maxFindingsBytes int
}

var _ usecase.ResultHandler = (*Handler)(nil)

// NewHandler returns a Handler configured by cfg.
func NewHandler(cfg Config, logger *slog.Logger) *Handler {
	cfg = cfg.withDefaults()
	policy := NewURLPolicy(cfg.AllowedHosts, cfg.AllowInsecureHTTP)
	return &Handler{
		sender:           newSender(cfg.Secret, policy, cfg.Retry, cfg.RequestTimeout, logger),
		maxFindingsBytes: cfg.MaxFindingsBytes,
	}
}

// OnSuccess sends the callback for a run that succeeded with result.
func (h *Handler) OnSuccess(ctx context.Context, tr *taskrun.TaskRun, result *engine.TaskResult) error {
	return h.send(ctx, tr, result, "")
}

// OnFailure sends the callback for a run that failed for reason. Any result
// the agent reported before the run failed is sent with it.
func (h *Handler) OnFailure(ctx context.Context, tr *taskrun.TaskRun, reason string) error {
	return h.send(ctx, tr, tr.Result, reason)
}

func (h *Handler) send(ctx context.Context, tr *taskrun.TaskRun, result *engine.TaskResult, reason string) error {
	status, ended := EndedStatus(tr)
	if !ended {
		return fmt.Errorf("%w: task run %q has not ended", ErrNotSent, tr.ID)
	}
	payload := newPayload(tr, status, result, reason, h.maxFindingsBytes)
	return h.sender.Send(ctx, tr.CallbackURL, payload)
}

func (c Config) withDefaults() Config {
	if c.RequestTimeout <= 0 {
		c.RequestTimeout = DefaultRequestTimeout
	}
	if c.Retry.MaxAttempts <= 0 {
		c.Retry.MaxAttempts = DefaultMaxAttempts
	}
	if c.Retry.InitialBackoff <= 0 {
		c.Retry.InitialBackoff = DefaultInitialBackoff
	}
	if c.Retry.MaxBackoff <= 0 {
		c.Retry.MaxBackoff = DefaultMaxBackoff
	}
	if c.MaxFindingsBytes <= 0 {
		c.MaxFindingsBytes = DefaultMaxFindingsBytes
	}
	return c
}
