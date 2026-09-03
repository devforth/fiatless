package webhooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fiatless/internal/testutil"
	"strconv"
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

// TestSignatureVerifiesAndRejectsTampering pins the documented scheme from the
// receiving end: an integrator verifying with their secret, at the moment the
// request arrives, accepts our signature and rejects everything else.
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
	if err := testutil.VerifyWebhookSignature(secret, signature, signedAt, body); err != nil {
		t.Fatalf("a correctly signed body failed verification: %v", err)
	}

	for _, test := range []struct {
		name       string
		secret     string
		signature  string
		receivedAt time.Time
		body       []byte
		want       error
	}{
		{"tampered body", secret, signature, signedAt, append(body, ' '), testutil.ErrWebhookSignatureMismatch},
		{"wrong secret", "whsec_deadbeef", signature, signedAt, body, testutil.ErrWebhookSignatureMismatch},
		{"garbage signature", secret, "t=1,w=300,v1=zz", signedAt, body, testutil.ErrWebhookSignatureMalformed},
		{"missing digest", secret, "t=1700000000,w=300", signedAt, body, testutil.ErrWebhookSignatureMalformed},
		{"missing window", secret, "t=1700000000,v1=" + strings.Repeat("ab", 32), signedAt, body, testutil.ErrWebhookSignatureMalformed},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := testutil.VerifyWebhookSignature(
				test.secret, test.signature, test.receivedAt, test.body,
			); !errors.Is(err, test.want) {
				t.Fatalf("verification error = %v, want %v", err, test.want)
			}
		})
	}
}

// TestAReceiverEnforcesTheFreshnessWindow is the replay contract, checked the
// only way that matters: from the receiver's side, with nothing but the request
// and its own clock.
//
// The window travels inside the signature and is covered by the MAC. A receiver
// therefore needs no configuration to enforce it, and an attacker holding a
// captured delivery cannot widen it — editing `w` invalidates the digest, which
// the "stretched window" case below proves.
func TestAReceiverEnforcesTheFreshnessWindow(t *testing.T) {
	signer := testSigner(t)
	endpoint := uuid.New()
	signedAt := time.Unix(1_700_000_000, 0).UTC()
	body := []byte(`{"id":"evt_1","type":"withdrawal.confirmed"}`)

	secret, err := signer.EndpointSecret(endpoint, 1)
	if err != nil {
		t.Fatal(err)
	}
	signature, err := signer.Sign(endpoint, 1, signedAt, body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(signature, "w="+strconv.Itoa(int(FreshnessWindow/time.Second))) {
		t.Fatalf("signature %q does not carry the freshness window", signature)
	}

	for _, test := range []struct {
		name       string
		receivedAt time.Time
		want       error
	}{
		{"delivered now", signedAt, nil},
		{"inside the window", signedAt.Add(FreshnessWindow - time.Second), nil},
		{"receiver clock is ahead", signedAt.Add(-FreshnessWindow + time.Second), nil},
		{"replayed after the window", signedAt.Add(FreshnessWindow + time.Second), testutil.ErrWebhookSignatureExpired},
		{"replayed hours later", signedAt.Add(6 * time.Hour), testutil.ErrWebhookSignatureExpired},
		{"predated far ahead", signedAt.Add(-6 * time.Hour), testutil.ErrWebhookSignatureExpired},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := testutil.VerifyWebhookSignature(secret, signature, test.receivedAt, body); !errors.Is(err, test.want) {
				t.Fatalf("verification error = %v, want %v", err, test.want)
			}
		})
	}

	t.Run("stretched window", func(t *testing.T) {
		// The captured delivery, with its window rewritten to a year. The MAC
		// covers `w`, so this is a forgery rather than a longer-lived delivery.
		stretched := strings.Replace(signature,
			"w="+strconv.Itoa(int(FreshnessWindow/time.Second)), "w=31536000", 1)
		if stretched == signature {
			t.Fatal("the window was not rewritten; the test proves nothing")
		}
		if err := testutil.VerifyWebhookSignature(
			secret, stretched, signedAt.Add(6*time.Hour), body,
		); !errors.Is(err, testutil.ErrWebhookSignatureMismatch) {
			t.Fatalf("stretched-window error = %v, want testutil.ErrWebhookSignatureMismatch", err)
		}
	})
}

// TestADuplicateDeliveryIsOneEvent is the other half of at-least-once. Delivery
// retries are expected — a receiver that recorded the event but failed to answer
// 2xx will be sent it again, freshly signed, and both copies verify. Identity
// lives in the envelope `id`, not in the signature, so a receiver deduplicates
// on the event and never on the request.
func TestADuplicateDeliveryIsOneEvent(t *testing.T) {
	signer := testSigner(t)
	endpoint := uuid.New()
	secret, err := signer.EndpointSecret(endpoint, 1)
	if err != nil {
		t.Fatal(err)
	}
	first := time.Unix(1_700_000_000, 0).UTC()
	retry := first.Add(90 * time.Second)
	body := []byte(`{"id":"3f1b0c6e-0000-4000-8000-000000000001","type":"withdrawal.confirmed"}`)

	recorded := map[string]int{}
	for _, attempt := range []time.Time{first, retry} {
		signature, err := signer.Sign(endpoint, 1, attempt, body)
		if err != nil {
			t.Fatal(err)
		}
		// Each attempt is signed at its own time, so each is fresh on arrival:
		// a retry must not be mistaken for a replay.
		if err := testutil.VerifyWebhookSignature(secret, signature, attempt, body); err != nil {
			t.Fatalf("delivery attempt at %s failed verification: %v", attempt, err)
		}
		var envelope struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(body, &envelope); err != nil {
			t.Fatal(err)
		}
		recorded[envelope.ID]++
	}
	if len(recorded) != 1 || recorded["3f1b0c6e-0000-4000-8000-000000000001"] != 2 {
		t.Fatalf("recorded = %v, want two verified deliveries of one event id", recorded)
	}

	// And the first attempt's signature, kept and replayed after the window,
	// is refused — which is what stops a captured retry from being reusable.
	stale, err := signer.Sign(endpoint, 1, first, body)
	if err != nil {
		t.Fatal(err)
	}
	if err := testutil.VerifyWebhookSignature(
		secret, stale, first.Add(FreshnessWindow+time.Second), body,
	); !errors.Is(err, testutil.ErrWebhookSignatureExpired) {
		t.Fatalf("replayed first attempt error = %v, want testutil.ErrWebhookSignatureExpired", err)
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
