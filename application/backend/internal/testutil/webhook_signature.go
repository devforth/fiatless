package testutil

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Independent of webhooks.Sign, so tests verify the documented format, not the signer's output.
var (
	ErrWebhookSignatureMalformed = errors.New("malformed webhook signature")
	ErrWebhookSignatureMismatch  = errors.New("webhook signature does not match the body")
	ErrWebhookSignatureExpired   = errors.New("webhook signature is outside its freshness window")
)

// How far webhook-timestamp may be from the receiver's clock, as the Standard Webhooks libraries allow.
const WebhookSignatureTolerance = 5 * time.Minute

// Standard Webhooks' check, written from its spec: secret is the whole whsec_ string, and a request passes when one v1
// entry of webhook-signature matches "<webhook-id>.<webhook-timestamp>.<body>".
func VerifyWebhookSignature(secret string, headers http.Header, receivedAt time.Time, body []byte) error {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	id, stamp, signatures := headers.Get("webhook-id"), headers.Get("webhook-timestamp"), headers.Get("webhook-signature")
	signedAt, stampErr := strconv.ParseInt(stamp, 10, 64)
	if err != nil || !strings.HasPrefix(secret, "whsec_") || id == "" || stampErr != nil || signatures == "" {
		return ErrWebhookSignatureMalformed
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + stamp + "."))
	mac.Write(body)
	expected, matched := mac.Sum(nil), false
	for _, entry := range strings.Fields(signatures) {
		version, value, _ := strings.Cut(entry, ",")
		provided, err := base64.StdEncoding.DecodeString(value)
		matched = matched || version == "v1" && err == nil && hmac.Equal(provided, expected)
	}
	if !matched {
		return ErrWebhookSignatureMismatch
	}
	if skew := receivedAt.Sub(time.Unix(signedAt, 0)); skew > WebhookSignatureTolerance || -skew > WebhookSignatureTolerance {
		return ErrWebhookSignatureExpired
	}
	return nil
}
