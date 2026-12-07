package callback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// ErrNotSent marks an error returned before any request was made: the URL
// is not allowed, no signing secret is configured, or the run has not ended.
// Retrying such a callback cannot succeed until the configuration changes.
var ErrNotSent = errors.New("callback not sent")

// RetryPolicy bounds how often, and how far apart, a callback is attempted.
// A request is retried when it could not be sent or the receiver answered
// with a 5xx status; any other answer is final.
type RetryPolicy struct {
	// MaxAttempts is the most requests made for one callback.
	MaxAttempts int
	// InitialBackoff is the wait before the second attempt. Each later wait
	// doubles, up to MaxBackoff.
	InitialBackoff time.Duration
	// MaxBackoff caps the wait between attempts.
	MaxBackoff time.Duration
}

// Sender posts signed payloads to callback URLs.
type Sender struct {
	client         *http.Client
	secret         []byte
	policy         URLPolicy
	retry          RetryPolicy
	requestTimeout time.Duration
	now            func() time.Time
	logger         *slog.Logger
}

// newSender returns a Sender. It never follows a redirect: the target of a
// redirect has not been checked against the URL policy, so a 3xx answer is
// a failed delivery.
func newSender(secret []byte, policy URLPolicy, retry RetryPolicy, requestTimeout time.Duration, logger *slog.Logger) *Sender {
	return &Sender{
		client: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		secret:         secret,
		policy:         policy,
		retry:          retry,
		requestTimeout: requestTimeout,
		now:            time.Now,
		logger:         logger,
	}
}

// Send posts payload to rawURL, signed, retrying as the retry policy allows.
// It fails closed: with no signing secret, or a URL the policy does not
// allow, it makes no request and returns an error wrapping ErrNotSent.
func (s *Sender) Send(ctx context.Context, rawURL string, payload Payload) error {
	if err := s.checkSendable(rawURL); err != nil {
		return err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encoding callback payload: %w", err)
	}
	return s.deliver(ctx, rawURL, body)
}

func (s *Sender) checkSendable(rawURL string) error {
	if len(s.secret) == 0 {
		return fmt.Errorf("%w: no callback signing secret is configured", ErrNotSent)
	}
	if err := s.policy.Check(rawURL); err != nil {
		return fmt.Errorf("%w: %w", ErrNotSent, err)
	}
	return nil
}

// deliver makes up to MaxAttempts requests, stopping at the first that is
// accepted or that fails in a way a retry would not change.
func (s *Sender) deliver(ctx context.Context, rawURL string, body []byte) error {
	maxAttempts := max(s.retry.MaxAttempts, 1)
	for attempt := 1; ; attempt++ {
		retryable, err := s.post(ctx, rawURL, body)
		if err == nil {
			return nil
		}
		err = fmt.Errorf("attempt %d of %d: %w", attempt, maxAttempts, err)
		if !retryable || attempt == maxAttempts {
			return err
		}
		s.logger.WarnContext(ctx, "callback attempt failed; will retry", "error", err)
		if err := sleep(ctx, s.backoff(attempt)); err != nil {
			return fmt.Errorf("waiting to retry callback: %w", err)
		}
	}
}

// post makes one signed request and reports whether a failure is worth
// retrying. The signature is made afresh for each attempt, so the timestamp
// a receiver checks is that of the request it received.
func (s *Sender) post(ctx context.Context, rawURL string, body []byte) (bool, error) {
	reqCtx, cancel := context.WithTimeout(ctx, s.requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, rawURL, bytes.NewReader(body))
	if err != nil {
		return false, fmt.Errorf("building callback request: %w", err)
	}
	timestamp := strconv.FormatInt(s.now().Unix(), 10)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(TimestampHeader, timestamp)
	req.Header.Set(SignatureHeader, Sign(s.secret, timestamp, body))

	resp, err := s.client.Do(req)
	if err != nil {
		// A cancelled parent context means the controller is stopping, so
		// another attempt would only be cancelled too.
		if ctx.Err() != nil {
			return false, fmt.Errorf("sending callback: %w", ctx.Err())
		}
		return true, fmt.Errorf("sending callback: %w", withoutURL(err))
	}
	defer func() { _ = resp.Body.Close() }()
	return classifyStatus(resp.StatusCode)
}

// classifyStatus turns the receiver's answer into nil for a 2xx status, or
// an error and whether a retry could change it.
func classifyStatus(code int) (bool, error) {
	switch {
	case code >= 200 && code < 300:
		return false, nil
	case code >= 500:
		return true, fmt.Errorf("callback receiver answered %d", code)
	default:
		return false, fmt.Errorf("callback receiver answered %d", code)
	}
}

// withoutURL drops any URL that net/http puts in its errors. The error is
// logged and stored on the run, and a callback URL can carry a token in its
// path or query. Besides the outer url.Error, the nested error can quote a
// URL too: a malformed redirect Location, which a receiver could have built
// from the callback URL, is reported in full. So the nested error is kept
// only when it is a kind known to carry no URL; otherwise only its type is.
func withoutURL(err error) error {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return err
	}
	inner := urlErr.Err
	var opErr *net.OpError
	switch {
	case errors.Is(inner, context.Canceled),
		errors.Is(inner, context.DeadlineExceeded),
		errors.Is(inner, io.EOF),
		errors.Is(inner, io.ErrUnexpectedEOF),
		errors.As(inner, &opErr):
		return inner
	default:
		return fmt.Errorf("%s request failed (%T)", urlErr.Op, inner)
	}
}

// backoff returns the wait after the given failed attempt.
func (s *Sender) backoff(attempt int) time.Duration {
	wait := s.retry.InitialBackoff
	for i := 1; i < attempt && wait < s.retry.MaxBackoff; i++ {
		wait *= 2
	}
	return min(wait, s.retry.MaxBackoff)
}

// sleep waits for d, or until ctx is done.
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
