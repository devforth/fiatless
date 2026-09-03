package testutil

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
)

// The receiver's side of the webhook signature scheme, implemented
// independently of webhooks.Sign so a test verifies the documented format
// rather than whatever the signer happens to emit.
var (
	ErrWebhookSignatureMalformed = errors.New("malformed webhook signature")
	ErrWebhookSignatureMismatch  = errors.New("webhook signature does not match the body")
	ErrWebhookSignatureExpired   = errors.New("webhook signature is outside its freshness window")
)

// VerifyWebhookSignature checks "t=<unix>,w=<seconds>,v1=<hex hmac>" against
// the receiver's own clock, receivedAt. The error names which check failed.
func VerifyWebhookSignature(secret string, signature string, receivedAt time.Time, body []byte) error {
	timestamp, window, provided, ok := parseWebhookSignature(signature)
	if !ok {
		return ErrWebhookSignatureMalformed
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(timestamp, 10)))
	mac.Write([]byte("."))
	mac.Write([]byte(strconv.FormatInt(window, 10)))
	mac.Write([]byte("."))
	mac.Write(body)
	if !hmac.Equal(provided, mac.Sum(nil)) {
		return ErrWebhookSignatureMismatch
	}
	skew := receivedAt.UTC().Unix() - timestamp
	if skew < 0 {
		skew = -skew
	}
	if skew > window {
		return ErrWebhookSignatureExpired
	}
	return nil
}

func parseWebhookSignature(signature string) (int64, int64, []byte, bool) {
	var timestamp, window int64
	var digest []byte
	for _, part := range strings.Split(signature, ",") {
		name, value, found := strings.Cut(strings.TrimSpace(part), "=")
		if !found {
			return 0, 0, nil, false
		}
		switch name {
		case "t":
			parsed, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return 0, 0, nil, false
			}
			timestamp = parsed
		case "w":
			parsed, err := strconv.ParseInt(value, 10, 64)
			if err != nil || parsed <= 0 {
				return 0, 0, nil, false
			}
			window = parsed
		case "v1":
			decoded, err := hex.DecodeString(value)
			if err != nil || len(decoded) != sha256.Size {
				return 0, 0, nil, false
			}
			digest = decoded
		default:
			return 0, 0, nil, false
		}
	}
	if timestamp <= 0 || window <= 0 || digest == nil {
		return 0, 0, nil, false
	}
	return timestamp, window, digest, true
}
