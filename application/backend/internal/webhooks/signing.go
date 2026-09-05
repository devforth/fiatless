// Package webhooks delivers durable outbox events to project-owned HTTPS
// endpoints. Delivery is at-least-once with bounded retries: every attempt is
// recorded, a broken endpoint can never delay a healthy one, and an exhausted
// delivery is dead-lettered rather than dropped.
package webhooks

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
)

// SignatureHeader carries the timestamped signature an integrator verifies.
const SignatureHeader = "X-Fiatless-Signature"

var (
	ErrInvalidSigningKey = errors.New("invalid webhook signing key")
	ErrInvalidEndpoint   = errors.New("invalid webhook endpoint")
)

// Signer derives per-endpoint secrets from one deployment key; nothing secret
// is persisted, so rotation is a version bump and a database leak exposes no
// credential.
type Signer struct {
	key []byte
}

// NewSigner requires at least 32 bytes of key material.
func NewSigner(key []byte) (*Signer, error) {
	if len(key) < 32 {
		return nil, ErrInvalidSigningKey
	}
	return &Signer{key: append([]byte(nil), key...)}, nil
}

// EndpointSecret is the value shown to the integrator once, at registration.
func (s *Signer) EndpointSecret(endpointID uuid.UUID, version int) (string, error) {
	if s == nil || len(s.key) == 0 {
		return "", ErrInvalidSigningKey
	}
	if endpointID == uuid.Nil || version <= 0 {
		return "", ErrInvalidEndpoint
	}
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte("fiatless-webhook-secret:v1:"))
	mac.Write([]byte(endpointID.String()))
	mac.Write([]byte(":"))
	mac.Write([]byte(strconv.Itoa(version)))
	return "whsec_" + hex.EncodeToString(mac.Sum(nil)), nil
}

// FreshnessWindow is how long a delivery stays acceptable. It is sent in the
// signature and covered by the MAC, so the receiver enforces it from the
// request alone and nobody can widen it by editing the header.
const FreshnessWindow = 5 * time.Minute

// Sign returns the header value for one request body:
//
//	t=<unix-seconds>,w=<window-seconds>,v1=<hex>
//
// The MAC covers "<t>.<w>.<body>", so neither the timestamp nor the window
// can be changed by a replay.
func (s *Signer) Sign(
	endpointID uuid.UUID,
	version int,
	signedAt time.Time,
	body []byte,
) (string, error) {
	secret, err := s.EndpointSecret(endpointID, version)
	if err != nil {
		return "", err
	}
	if signedAt.IsZero() {
		return "", ErrInvalidEndpoint
	}
	timestamp := strconv.FormatInt(signedAt.UTC().Unix(), 10)
	window := strconv.FormatInt(int64(FreshnessWindow/time.Second), 10)
	return fmt.Sprintf("t=%s,w=%s,v1=%s", timestamp, window,
		hex.EncodeToString(signatureMAC(secret, timestamp, window, body))), nil
}

func signatureMAC(secret, timestamp, window string, body []byte) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write([]byte(window))
	mac.Write([]byte("."))
	mac.Write(body)
	return mac.Sum(nil)
}
