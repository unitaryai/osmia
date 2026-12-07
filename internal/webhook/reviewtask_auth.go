package webhook

import (
	"crypto/hmac"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/unitaryai/osmia/internal/callback"
)

// verifyReviewTaskSignature checks that a review task request was signed
// with secret, the same way Osmia signs its own callbacks: the
// callback.SignatureHeader carries "sha256=" and the hex HMAC-SHA256 of the
// callback.TimestampHeader value, a full stop and the raw body. The
// timestamp, in Unix seconds, must be within window of now in either
// direction, so a captured request cannot be replayed later. The returned
// error says what is wrong without quoting either header.
func verifyReviewTaskSignature(secret []byte, header http.Header, body []byte, now time.Time, window time.Duration) error {
	timestamp := header.Get(callback.TimestampHeader)
	if timestamp == "" {
		return fmt.Errorf("missing %s header", callback.TimestampHeader)
	}
	signature := header.Get(callback.SignatureHeader)
	if signature == "" {
		return fmt.Errorf("missing %s header", callback.SignatureHeader)
	}

	signedAt, err := parseUnixSeconds(timestamp)
	if err != nil {
		return fmt.Errorf("%s header must be a Unix time in seconds", callback.TimestampHeader)
	}
	if skew := now.Sub(signedAt); skew > window || skew < -window {
		return fmt.Errorf("%s header is outside the allowed window of %s", callback.TimestampHeader, window)
	}

	if !strings.HasPrefix(signature, "sha256=") {
		return fmt.Errorf("%s header must start with sha256=", callback.SignatureHeader)
	}
	expected := callback.Sign(secret, timestamp, body)
	if !hmac.Equal([]byte(expected), []byte(signature)) {
		return fmt.Errorf("signature does not match")
	}
	return nil
}

// parseUnixSeconds parses a timestamp made only of decimal digits. Signs,
// spaces, fractions and leading zeros are refused, so exactly one spelling
// of each instant is accepted.
func parseUnixSeconds(value string) (time.Time, error) {
	for _, c := range value {
		if c < '0' || c > '9' {
			return time.Time{}, fmt.Errorf("not a decimal number")
		}
	}
	if len(value) > 1 && value[0] == '0' {
		return time.Time{}, fmt.Errorf("has a leading zero")
	}
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(seconds, 0), nil
}
