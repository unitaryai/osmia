package callback

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testSecret = "shared-secret"

// receivedRequest is one request a test receiver saw.
type receivedRequest struct {
	header http.Header
	body   []byte
}

// testReceiver answers each request with the next of its responses, or the
// last one once they run out, and records what it received.
type testReceiver struct {
	t         *testing.T
	mu        sync.Mutex
	responses []func(w http.ResponseWriter)
	requests  []receivedRequest
	server    *httptest.Server
}

func newTestReceiver(t *testing.T, responses ...func(w http.ResponseWriter)) *testReceiver {
	t.Helper()
	rcv := &testReceiver{t: t, responses: responses}
	rcv.server = httptest.NewServer(http.HandlerFunc(rcv.serve))
	t.Cleanup(rcv.server.Close)
	return rcv
}

func (rcv *testReceiver) serve(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	require.NoError(rcv.t, err)
	rcv.mu.Lock()
	rcv.requests = append(rcv.requests, receivedRequest{header: r.Header.Clone(), body: body})
	respond := rcv.responses[min(len(rcv.requests), len(rcv.responses))-1]
	rcv.mu.Unlock()
	respond(w)
}

func (rcv *testReceiver) received() []receivedRequest {
	rcv.mu.Lock()
	defer rcv.mu.Unlock()
	return append([]receivedRequest(nil), rcv.requests...)
}

func answer(code int) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) { w.WriteHeader(code) }
}

// dropConnection closes the connection without an answer, as a network
// failure would.
func dropConnection(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

func testSender(secret string) *Sender {
	return newSender(
		[]byte(secret),
		NewURLPolicy([]string{"127.0.0.1"}, true),
		RetryPolicy{MaxAttempts: 3, InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond},
		time.Second,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
}

func testPayload() Payload {
	return Payload{Version: PayloadVersion, TaskID: "TICKET-1", TaskRunID: "tr-1", Status: StatusSucceeded}
}

func TestSenderSignsEachRequest(t *testing.T) {
	rcv := newTestReceiver(t, answer(http.StatusNoContent))
	s := testSender(testSecret)
	s.now = func() time.Time { return time.Unix(1700000000, 0) }

	require.NoError(t, s.Send(context.Background(), rcv.server.URL+"/results", testPayload()))

	got := rcv.received()
	require.Len(t, got, 1)
	assert.Equal(t, "application/json", got[0].header.Get("Content-Type"))
	assert.Equal(t, "1700000000", got[0].header.Get(TimestampHeader))
	assert.Equal(t, Sign([]byte(testSecret), "1700000000", got[0].body), got[0].header.Get(SignatureHeader))
	assert.JSONEq(t, `{"version":1,"task_id":"TICKET-1","task_run_id":"tr-1","status":"succeeded",
		"findings":null,"usage":{"cost_usd":0,"input_tokens":0,"output_tokens":0},
		"ended_at":"0001-01-01T00:00:00Z"}`, string(got[0].body))
}

func TestSenderRetryPolicy(t *testing.T) {
	tests := []struct {
		name         string
		responses    []func(w http.ResponseWriter)
		wantErr      string
		wantRequests int
	}{
		{
			name:         "a 5xx answer is retried",
			responses:    []func(w http.ResponseWriter){answer(http.StatusBadGateway), answer(http.StatusOK)},
			wantRequests: 2,
		},
		{
			name:         "a dropped connection is retried",
			responses:    []func(w http.ResponseWriter){dropConnection, answer(http.StatusOK)},
			wantRequests: 2,
		},
		{
			name:         "retries stop at the attempt limit",
			responses:    []func(w http.ResponseWriter){answer(http.StatusServiceUnavailable)},
			wantErr:      "attempt 3 of 3: callback receiver answered 503",
			wantRequests: 3,
		},
		{
			name:         "a 4xx answer is not retried",
			responses:    []func(w http.ResponseWriter){answer(http.StatusUnauthorized)},
			wantErr:      "attempt 1 of 3: callback receiver answered 401",
			wantRequests: 1,
		},
		{
			name:         "a 429 answer is not retried",
			responses:    []func(w http.ResponseWriter){answer(http.StatusTooManyRequests)},
			wantErr:      "callback receiver answered 429",
			wantRequests: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rcv := newTestReceiver(t, tt.responses...)

			err := testSender(testSecret).Send(context.Background(), rcv.server.URL, testPayload())

			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
				assert.NotErrorIs(t, err, ErrNotSent)
			}
			assert.Len(t, rcv.received(), tt.wantRequests)
		})
	}
}

// TestSenderErrorsDoNotRepeatTheURL checks that a failed request's error,
// which is logged and stored on the run, leaves out the URL, which can carry
// a token.
func TestSenderErrorsDoNotRepeatTheURL(t *testing.T) {
	rcv := newTestReceiver(t, dropConnection)

	err := testSender(testSecret).Send(context.Background(), rcv.server.URL+"/results?token=s3cret", testPayload())

	require.Error(t, err)
	assert.NotContains(t, err.Error(), "s3cret")
	assert.NotContains(t, err.Error(), rcv.server.URL)
}

// TestSenderErrorsDoNotRepeatAMalformedRedirect checks that a redirect whose
// Location net/http cannot parse, which it quotes in full in its error, does
// not put that Location in the error. A receiver could echo the callback URL,
// and its token, in it.
func TestSenderErrorsDoNotRepeatAMalformedRedirect(t *testing.T) {
	rcv := newTestReceiver(t, func(w http.ResponseWriter) {
		w.Header().Set("Location", "/results%zz?token=s3cret")
		w.WriteHeader(http.StatusFound)
	})

	err := testSender(testSecret).Send(context.Background(), rcv.server.URL+"/results?token=s3cret", testPayload())

	require.Error(t, err)
	assert.NotContains(t, err.Error(), "s3cret")
	assert.NotContains(t, err.Error(), "%zz")
}

// TestSenderDoesNotFollowRedirects checks that a receiver cannot point the
// signed request at a host the policy has not allowed.
func TestSenderDoesNotFollowRedirects(t *testing.T) {
	target := newTestReceiver(t, answer(http.StatusOK))
	rcv := newTestReceiver(t, func(w http.ResponseWriter) {
		w.Header().Set("Location", target.server.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
	})

	err := testSender(testSecret).Send(context.Background(), rcv.server.URL, testPayload())

	require.ErrorContains(t, err, "callback receiver answered 307")
	assert.Len(t, rcv.received(), 1)
	assert.Empty(t, target.received())
}

func TestSenderTimesOutEachRequest(t *testing.T) {
	release := make(chan struct{})
	rcv := newTestReceiver(t,
		func(w http.ResponseWriter) { <-release },
		answer(http.StatusOK),
	)
	// Registered after the receiver, so it runs first: the server cannot
	// close while the first request is still held.
	t.Cleanup(func() { close(release) })
	s := testSender(testSecret)
	s.requestTimeout = 50 * time.Millisecond

	require.NoError(t, s.Send(context.Background(), rcv.server.URL, testPayload()))
	assert.Len(t, rcv.received(), 2, "the request that timed out must be retried")
}

func TestSenderStopsWhenContextCancelled(t *testing.T) {
	rcv := newTestReceiver(t, answer(http.StatusOK))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := testSender(testSecret).Send(ctx, rcv.server.URL, testPayload())

	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, rcv.received())
}

func TestSenderFailsClosed(t *testing.T) {
	tests := []struct {
		name    string
		secret  string
		url     func(rcv *testReceiver) string
		wantErr string
	}{
		{
			name:    "no signing secret",
			url:     func(rcv *testReceiver) string { return rcv.server.URL },
			wantErr: "no callback signing secret is configured",
		},
		{
			name:    "host not allowed",
			secret:  testSecret,
			url:     func(*testReceiver) string { return "http://hooks.example.com/results" },
			wantErr: `callback host "hooks.example.com" is not in callbacks.allowed_hosts`,
		},
		{
			name:    "no URL",
			secret:  testSecret,
			url:     func(*testReceiver) string { return "" },
			wantErr: "is not https",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rcv := newTestReceiver(t, answer(http.StatusOK))

			err := testSender(tt.secret).Send(context.Background(), tt.url(rcv), testPayload())

			require.ErrorIs(t, err, ErrNotSent)
			assert.ErrorContains(t, err, tt.wantErr)
			assert.Empty(t, rcv.received())
		})
	}
}

func TestSenderBackoffDoublesUpToTheCap(t *testing.T) {
	s := &Sender{retry: RetryPolicy{InitialBackoff: time.Second, MaxBackoff: 5 * time.Second}}

	waits := make([]string, 0, 5)
	for attempt := 1; attempt <= 5; attempt++ {
		waits = append(waits, s.backoff(attempt).String())
	}

	assert.Equal(t, []string{"1s", "2s", "4s", "5s", "5s"}, waits)
}

func TestClassifyStatus(t *testing.T) {
	for _, code := range []int{200, 201, 202, 204} {
		retryable, err := classifyStatus(code)
		assert.NoError(t, err, strconv.Itoa(code))
		assert.False(t, retryable)
	}
	for _, code := range []int{301, 400, 403, 404, 409, 422} {
		retryable, err := classifyStatus(code)
		assert.Error(t, err, strconv.Itoa(code))
		assert.False(t, retryable, strconv.Itoa(code))
	}
	for _, code := range []int{500, 502, 503, 504} {
		retryable, err := classifyStatus(code)
		assert.Error(t, err, strconv.Itoa(code))
		assert.True(t, retryable, strconv.Itoa(code))
	}
}
