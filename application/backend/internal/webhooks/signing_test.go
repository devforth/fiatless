package webhooks

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func testSigner(t *testing.T) *Signer {
	t.Helper()
	signer, err := NewSigner(bytes.Repeat([]byte("k"), 32))
	if err != nil {
		t.Fatalf("new signer: %v", err)
	}
	return signer
}

func TestSignerRejectsShortKeys(t *testing.T) {
	if _, err := NewSigner(bytes.Repeat([]byte("k"), 31)); err != ErrInvalidSigningKey {
		t.Fatalf("short key error = %v, want ErrInvalidSigningKey", err)
	}
}

// TestEndpointSecretIsDeterministicAndVersioned proves a secret never needs
// storing: it is reproducible from the deployment key, and a version bump
// rotates it.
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
	if !strings.HasPrefix(first, "whsec_") {
		t.Fatalf("endpoint secret = %q, want whsec_ prefix", first)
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

// TestSignatureVerifiesAndRejectsTampering pins the documented scheme: an
// integrator verifying with their secret accepts our signature, and any change
// to the body, timestamp, secret or endpoint fails.
func TestSignatureVerifiesAndRejectsTampering(t *testing.T) {
	signer := testSigner(t)
	endpoint := uuid.New()
	signedAt := time.Unix(1_700_000_000, 0).UTC()
	body := []byte(`{"id":"evt_1","type":"deposit.confirmed"}`)

	secret, err := signer.EndpointSecret(endpoint, 1)
	if err != nil {
		t.Fatal(err)
	}
	signature, err := signer.Sign(endpoint, 1, signedAt, body)
	if err != nil {
		t.Fatal(err)
	}
	if !VerifySignature(secret, signature, signedAt, body) {
		t.Fatal("a correctly signed body failed verification")
	}

	for _, test := range []struct {
		name      string
		secret    string
		signature string
		signedAt  time.Time
		body      []byte
	}{
		{"tampered body", secret, signature, signedAt, append(body, ' ')},
		{"wrong secret", "whsec_deadbeef", signature, signedAt, body},
		{"replayed timestamp", secret, signature, signedAt.Add(time.Second), body},
		{"garbage signature", secret, "t=1,v1=zz", signedAt, body},
		{"missing digest", secret, "t=1700000000", signedAt, body},
	} {
		t.Run(test.name, func(t *testing.T) {
			if VerifySignature(test.secret, test.signature, test.signedAt, test.body) {
				t.Fatal("verification accepted invalid evidence")
			}
		})
	}
}

// TestRetryDelayGrowsAndCaps proves an outage costs a bounded number of
// attempts rather than a hot loop.
func TestRetryDelayGrowsAndCaps(t *testing.T) {
	if got := RetryDelay(1); got != retryBaseDelay {
		t.Fatalf("first retry = %s, want %s", got, retryBaseDelay)
	}
	if got := RetryDelay(2); got != 2*retryBaseDelay {
		t.Fatalf("second retry = %s, want %s", got, 2*retryBaseDelay)
	}
	previous := time.Duration(0)
	for attempt := 1; attempt <= 40; attempt++ {
		delay := RetryDelay(attempt)
		if delay < previous {
			t.Fatalf("retry delay shrank at attempt %d", attempt)
		}
		if delay > retryMaxDelay {
			t.Fatalf("retry delay %s exceeded the cap %s", delay, retryMaxDelay)
		}
		previous = delay
	}
	if RetryDelay(40) != retryMaxDelay {
		t.Fatal("retry delay never reached its cap")
	}
}
