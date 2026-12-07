package callback

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestSignKnownAnswer pins the signature to a value computed independently,
// with: printf '%s' '1700000000.<body>' | openssl dgst -sha256 -hmac shared-secret
// so that a change to what is signed, or how, cannot pass unnoticed: every
// receiver verifying callbacks depends on it.
func TestSignKnownAnswer(t *testing.T) {
	body := []byte(`{"task_run_id":"tr-1","status":"succeeded"}`)

	got := Sign([]byte("shared-secret"), "1700000000", body)

	assert.Equal(t, "sha256=ed3562b2a4b89013e86922ca691f33b8a47677a3f306084b2ac5ee6bc75095e7", got)
}

func TestSignCoversTimestampBodyAndSecret(t *testing.T) {
	secret := []byte("shared-secret")
	body := []byte(`{"status":"failed"}`)
	base := Sign(secret, "1700000000", body)

	assert.NotEqual(t, base, Sign(secret, "1700000001", body), "a replayed body with a new timestamp must not keep its signature")
	assert.NotEqual(t, base, Sign(secret, "1700000000", []byte(`{"status":"succeeded"}`)))
	assert.NotEqual(t, base, Sign([]byte("other-secret"), "1700000000", body))
}
