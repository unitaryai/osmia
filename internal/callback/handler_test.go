package callback

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
)

func testHandler(maxFindingsBytes int) *Handler {
	return NewHandler(Config{
		Secret:            []byte(testSecret),
		AllowedHosts:      []string{"127.0.0.1"},
		AllowInsecureHTTP: true,
		Retry:             RetryPolicy{MaxAttempts: 2, InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond},
		MaxFindingsBytes:  maxFindingsBytes,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func endedRun(state taskrun.State, callbackURL string) *taskrun.TaskRun {
	return &taskrun.TaskRun{ID: "tr-1", TicketID: "TICKET-1", State: state, CallbackURL: callbackURL}
}

func decodePayload(t *testing.T, body []byte) Payload {
	t.Helper()
	var p Payload
	require.NoError(t, json.Unmarshal(body, &p))
	return p
}

func TestHandlerOnSuccessSendsTheResult(t *testing.T) {
	rcv := newTestReceiver(t, answer(http.StatusOK))
	tr := endedRun(taskrun.StateSucceeded, rcv.server.URL)
	result := &engine.TaskResult{Success: true, Summary: "checked", RawStructured: json.RawMessage(`{"items":[1]}`)}

	require.NoError(t, testHandler(0).OnSuccess(context.Background(), tr, result))

	got := rcv.received()
	require.Len(t, got, 1)
	p := decodePayload(t, got[0].body)
	assert.Equal(t, StatusSucceeded, p.Status)
	assert.Equal(t, "checked", p.Summary)
	assert.JSONEq(t, `{"items":[1]}`, string(p.Findings))
}

func TestHandlerOnFailureSendsTheReasonAndAnyResult(t *testing.T) {
	rcv := newTestReceiver(t, answer(http.StatusOK))
	tr := endedRun(taskrun.StateFailed, rcv.server.URL)
	tr.Result = &engine.TaskResult{RawStructured: json.RawMessage(`{"partial":true}`)}

	require.NoError(t, testHandler(0).OnFailure(context.Background(), tr, "pod OOMKilled"))

	got := rcv.received()
	require.Len(t, got, 1)
	p := decodePayload(t, got[0].body)
	assert.Equal(t, StatusFailed, p.Status)
	assert.Equal(t, "pod OOMKilled", p.Reason)
	assert.JSONEq(t, `{"partial":true}`, string(p.Findings))
}

func TestHandlerAppliesTheFindingsLimit(t *testing.T) {
	rcv := newTestReceiver(t, answer(http.StatusOK))
	tr := endedRun(taskrun.StateSucceeded, rcv.server.URL)
	result := &engine.TaskResult{RawStructured: json.RawMessage(`{"items":[1,2,3,4,5]}`)}

	require.NoError(t, testHandler(8).OnSuccess(context.Background(), tr, result))

	p := decodePayload(t, rcv.received()[0].body)
	assert.JSONEq(t, "null", string(p.Findings))
	assert.Contains(t, p.FindingsError, "more than the limit of 8")
}

func TestHandlerRefusesARunThatHasNotEnded(t *testing.T) {
	rcv := newTestReceiver(t, answer(http.StatusOK))
	tr := endedRun(taskrun.StateRunning, rcv.server.URL)

	err := testHandler(0).OnFailure(context.Background(), tr, "")

	require.ErrorIs(t, err, ErrNotSent)
	assert.Empty(t, rcv.received())
}

func TestNewHandlerAppliesDefaults(t *testing.T) {
	h := NewHandler(Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	assert.Equal(t, DefaultMaxFindingsBytes, h.maxFindingsBytes)
	assert.Equal(t, DefaultRequestTimeout, h.sender.requestTimeout)
	assert.Equal(t, RetryPolicy{
		MaxAttempts:    DefaultMaxAttempts,
		InitialBackoff: DefaultInitialBackoff,
		MaxBackoff:     DefaultMaxBackoff,
	}, h.sender.retry)
}
