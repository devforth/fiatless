// Package webhooks delivers outbox events at least once; exhausted deliveries are dead-lettered, never dropped.
package webhooks

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"
)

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

// Standard Webhooks' form: whsec_ and the base64 of the 32 bytes the MAC is keyed with.
func (s *Signer) EndpointSecret(endpointID uuid.UUID, version int) (string, error) {
	key, err := s.endpointKey(endpointID, version)
	if err != nil {
		return "", err
	}
	return "whsec_" + base64.StdEncoding.EncodeToString(key), nil
}

func (s *Signer) endpointKey(endpointID uuid.UUID, version int) ([]byte, error) {
	if s == nil || len(s.key) == 0 {
		return nil, ErrInvalidSigningKey
	}
	if endpointID == uuid.Nil || version <= 0 {
		return nil, ErrInvalidEndpoint
	}
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte("fiatless-webhook-secret:v1:"))
	mac.Write([]byte(endpointID.String()))
	mac.Write([]byte(":"))
	mac.Write([]byte(strconv.Itoa(version)))
	return mac.Sum(nil), nil
}

// The webhook-signature header of Standard Webhooks: "v1," and the base64 HMAC-SHA256 of "<id>.<unix seconds>.<body>".
func (s *Signer) Sign(
	endpointID uuid.UUID,
	version int,
	messageID uuid.UUID,
	signedAt time.Time,
	body []byte,
) (string, error) {
	key, err := s.endpointKey(endpointID, version)
	if err != nil {
		return "", err
	}
	if messageID == uuid.Nil || signedAt.IsZero() {
		return "", ErrInvalidEndpoint
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(messageID.String() + "." + strconv.FormatInt(signedAt.Unix(), 10) + "."))
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)), nil
}
