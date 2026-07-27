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
	"strings"
	"time"

	"github.com/google/uuid"
)

// SignatureHeader carries the timestamped signature an integrator verifies.
const SignatureHeader = "X-Fiatless-Signature"

var (
	ErrInvalidSigningKey = errors.New("invalid webhook signing key")
	ErrInvalidEndpoint   = errors.New("invalid webhook endpoint")
)

// Signer derives per-endpoint secrets from one deployment key. Nothing secret
// is ever persisted: a secret is a pure function of the deployment key, the
// endpoint identity, and its secret version, so rotation is a version bump and
// a database leak exposes no credential.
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
// They store it and use it to verify every signature we send.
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

// Sign returns the header value for one request body. The timestamp is inside
// the signed material, so a captured request cannot be replayed later against a
// receiver that enforces a freshness window.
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
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(body)
	return fmt.Sprintf("t=%s,v1=%s", timestamp, hex.EncodeToString(mac.Sum(nil))), nil
}

// VerifySignature is the check an integrator performs. It exists here so the
// documented scheme has one executable definition that tests pin.
func VerifySignature(secret string, signature string, signedAt time.Time, body []byte) bool {
	timestamp, provided, ok := parseSignature(signature)
	if !ok || timestamp != signedAt.UTC().Unix() {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(timestamp, 10)))
	mac.Write([]byte("."))
	mac.Write(body)
	return hmac.Equal(provided, mac.Sum(nil))
}

func parseSignature(signature string) (int64, []byte, bool) {
	var timestamp int64
	var digest []byte
	for _, part := range strings.Split(signature, ",") {
		name, value, found := strings.Cut(strings.TrimSpace(part), "=")
		if !found {
			return 0, nil, false
		}
		switch name {
		case "t":
			parsed, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return 0, nil, false
			}
			timestamp = parsed
		case "v1":
			decoded, err := hex.DecodeString(value)
			if err != nil || len(decoded) != sha256.Size {
				return 0, nil, false
			}
			digest = decoded
		}
	}
	if timestamp == 0 || len(digest) != sha256.Size {
		return 0, nil, false
	}
	return timestamp, digest, true
}
