package webhooks_test

import (
	"bytes"
	"encoding/base64"
	"errors"
	"github.com/devforth/fiatless/application/backend/internal/webhooks"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func testSigner(t *testing.T) *webhooks.Signer {
	t.Helper()
	signer, err := webhooks.NewSigner(bytes.Repeat([]byte("k"), 32))
	if err != nil {
		t.Fatalf("new signer: %v", err)
	}
	return signer
}

func TestSignerRejectsShortKeys(t *testing.T) {
	if _, err := webhooks.NewSigner(bytes.Repeat([]byte("k"), 31)); !errors.Is(err, webhooks.ErrInvalidSigningKey) {
		t.Fatalf("short key error = %v, want webhooks.ErrInvalidSigningKey", err)
	}
}

// Standard Webhooks: whsec_ and the base64 of 24 to 64 key bytes; ours are 32.
func TestEndpointSecretIsDeterministicAndVersioned(t *testing.T) {
	signer := testSigner(t)
	endpoint := uuid.New()

	first, err := signer.EndpointSecret(endpoint, 1)
	if err != nil {
		t.Fatal(err)
	}
	again, err := signer.EndpointSecret(endpoint, 1)
	if err != nil {
		t.Fatal(err)
	}
	if first != again {
		t.Fatal("endpoint secret is not deterministic")
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(first, "whsec_"))
	if !strings.HasPrefix(first, "whsec_") || err != nil || len(key) != 32 {
		t.Fatalf("endpoint secret = %q (%d key bytes, %v), want whsec_ and the base64 of 32 bytes", first, len(key), err)
	}

	rotated, err := signer.EndpointSecret(endpoint, 2)
	if err != nil {
		t.Fatal(err)
	}
	if rotated == first {
		t.Fatal("bumping the secret version must rotate the secret")
	}

	other, err := signer.EndpointSecret(uuid.New(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if other == first {
		t.Fatal("two endpoints must not share a secret")
	}
}

func TestRetryDelayGrowsAndCaps(t *testing.T) {
	if got := webhooks.RetryDelay(1); got != webhooks.RetryBaseDelay {
		t.Fatalf("first retry = %s, want %s", got, webhooks.RetryBaseDelay)
	}
	if got := webhooks.RetryDelay(2); got != 2*webhooks.RetryBaseDelay {
		t.Fatalf("second retry = %s, want %s", got, 2*webhooks.RetryBaseDelay)
	}
	previous := time.Duration(0)
	for attempt := 1; attempt <= 40; attempt++ {
		delay := webhooks.RetryDelay(attempt)
		if delay < previous {
			t.Fatalf("retry delay shrank at attempt %d", attempt)
		}
		if delay > webhooks.RetryMaxDelay {
			t.Fatalf("retry delay %s exceeded the cap %s", delay, webhooks.RetryMaxDelay)
		}
		previous = delay
	}
	if webhooks.RetryDelay(40) != webhooks.RetryMaxDelay {
		t.Fatal("retry delay never reached its cap")
	}
}
