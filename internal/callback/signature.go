package callback

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
)

// Headers sent with every callback request.
const (
	// SignatureHeader carries Sign's result.
	SignatureHeader = "X-Osmia-Signature"
	// TimestampHeader carries the time the request was signed, in Unix
	// seconds. It is part of what is signed, so a receiver that rejects old
	// timestamps also rejects a captured request replayed later.
	TimestampHeader = "X-Osmia-Timestamp"
)

// signaturePrefix names the algorithm, as GitHub's X-Hub-Signature-256 does.
const signaturePrefix = "sha256="

// Sign returns the SignatureHeader value for body signed at timestamp:
// "sha256=" and the hex-encoded HMAC-SHA256, keyed with secret, of the
// timestamp, a full stop, and the body exactly as sent.
func Sign(secret []byte, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(body)
	return signaturePrefix + hex.EncodeToString(mac.Sum(nil))
}
