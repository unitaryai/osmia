package webhook

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/internal/callback"
)

func TestVerifyReviewTaskSignature(t *testing.T) {
	secret := []byte("shared-secret")
	body := []byte(`{"request_id":"req-1"}`)
	now := time.Unix(1_700_000_000, 0)
	window := 5 * time.Minute
	stamp := func(at time.Time) string { return strconv.FormatInt(at.Unix(), 10) }
	signed := func(at time.Time) http.Header {
		h := http.Header{}
		h.Set(callback.TimestampHeader, stamp(at))
		h.Set(callback.SignatureHeader, callback.Sign(secret, stamp(at), body))
		return h
	}

	tests := []struct {
		name    string
		header  http.Header
		body    []byte
		wantErr string
	}{
		{name: "valid signature", header: signed(now), body: body},
		{name: "valid at the edge of the past window", header: signed(now.Add(-window)), body: body},
		{name: "valid at the edge of the future window", header: signed(now.Add(window)), body: body},
		{
			name:    "missing timestamp",
			header:  http.Header{callback.SignatureHeader: []string{callback.Sign(secret, stamp(now), body)}},
			body:    body,
			wantErr: "missing X-Osmia-Timestamp header",
		},
		{
			name:    "missing signature",
			header:  http.Header{callback.TimestampHeader: []string{stamp(now)}},
			body:    body,
			wantErr: "missing X-Osmia-Signature header",
		},
		{
			name: "timestamp not a number",
			header: http.Header{
				callback.TimestampHeader: []string{"yesterday"},
				callback.SignatureHeader: []string{callback.Sign(secret, "yesterday", body)},
			},
			body:    body,
			wantErr: "must be a Unix time in seconds",
		},
		{
			name: "signed timestamp with a sign",
			header: http.Header{
				callback.TimestampHeader: []string{"+" + stamp(now)},
				callback.SignatureHeader: []string{callback.Sign(secret, "+"+stamp(now), body)},
			},
			body:    body,
			wantErr: "must be a Unix time in seconds",
		},
		{
			name: "signed timestamp with a leading zero",
			header: http.Header{
				callback.TimestampHeader: []string{"0" + stamp(now)},
				callback.SignatureHeader: []string{callback.Sign(secret, "0"+stamp(now), body)},
			},
			body:    body,
			wantErr: "must be a Unix time in seconds",
		},
		{name: "stale timestamp", header: signed(now.Add(-window - time.Second)), body: body, wantErr: "outside the allowed window"},
		{name: "future timestamp", header: signed(now.Add(window + time.Second)), body: body, wantErr: "outside the allowed window"},
		{
			name: "signature without its prefix",
			header: http.Header{
				callback.TimestampHeader: []string{stamp(now)},
				callback.SignatureHeader: []string{callback.Sign(secret, stamp(now), body)[len("sha256="):]},
			},
			body:    body,
			wantErr: "must start with sha256=",
		},
		{
			name: "signed with another secret",
			header: http.Header{
				callback.TimestampHeader: []string{stamp(now)},
				callback.SignatureHeader: []string{callback.Sign([]byte("other-secret"), stamp(now), body)},
			},
			body:    body,
			wantErr: "signature does not match",
		},
		{name: "body changed after signing", header: signed(now), body: []byte(`{"request_id":"req-2"}`), wantErr: "signature does not match"},
		{
			name: "timestamp changed after signing",
			header: http.Header{
				callback.TimestampHeader: []string{stamp(now.Add(time.Second))},
				callback.SignatureHeader: []string{callback.Sign(secret, stamp(now), body)},
			},
			body:    body,
			wantErr: "signature does not match",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := verifyReviewTaskSignature(secret, tt.header, tt.body, now, window)

			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

// TestVerifyReviewTaskSignatureKnownAnswer pins the scheme to the test
// vector published in docs/api/review-tasks.md, so the documented example
// and the server can never disagree.
func TestVerifyReviewTaskSignatureKnownAnswer(t *testing.T) {
	body := []byte(`{"request_id":"req-1","repo_url":"https://git.example.com/acme/app.git","checkout_ref":"refs/heads/main","prompt":"Review this change.","callback_url":"https://hooks.example.com/reviews"}`)
	header := http.Header{}
	header.Set(callback.TimestampHeader, "1700000000")
	header.Set(callback.SignatureHeader, "sha256=7b43aa95852aab1d9635eba25a21c777e0e500869fb33cbcee644078b29db173")

	err := verifyReviewTaskSignature([]byte("shared-secret"), header, body, time.Unix(1_700_000_000, 0), 5*time.Minute)

	assert.NoError(t, err)
}
