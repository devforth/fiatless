// Package webhooks delivers outbox events at least once; exhausted deliveries are dead-lettered, never dropped.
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

const SignatureHeader = "X-Fiatless-Signature"

var (
	ErrInvalidSigningKey = errors.New("invalid webhook signing key")
	ErrInvalidEndpoint   = errors.New("invalid webhook endpoint")
)

// Per-endpoint secrets derive from the deployment key and are never persisted.
type Signer struct {
	key []byte
}

func NewSigner(key []byte) (*Signer, error) {
	if len(key) < 32 {
		return nil, ErrInvalidSigningKey
	}
	return &Signer{key: append([]byte(nil), key...)}, nil
}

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

// Sent in the signature and covered by the MAC, so it cannot be widened.
const FreshnessWindow = 5 * time.Minute

// Header: t=<unix>,w=<window-seconds>,v1=<hex>; the MAC covers "<t>.<w>.<body>".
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
