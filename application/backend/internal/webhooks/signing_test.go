package webhooks_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/webhooks"
	"net/http"
	"strconv"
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

// The three Standard Webhooks headers a delivery of the event id carries, signed at signedAt.
func signedHeaders(t *testing.T, signer *webhooks.Signer, endpoint, id uuid.UUID, signedAt time.Time, body []byte) http.Header {
	t.Helper()
	signature, err := signer.Sign(endpoint, 1, id, signedAt, body)
	if err != nil {
		t.Fatal(err)
	}
	header := http.Header{}
	header.Set("webhook-id", id.String())
	header.Set("webhook-timestamp", strconv.FormatInt(signedAt.Unix(), 10))
	header.Set("webhook-signature", signature)
	return header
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

func TestSignatureVerifiesAndRejectsTampering(t *testing.T) {
	signer := testSigner(t)
	endpoint, id := uuid.New(), uuid.New()
	signedAt := time.Unix(1_700_000_000, 0).UTC()
	body := []byte(`{"id":"evt_1","type":"deposit.confirmed"}`)

	secret, err := signer.EndpointSecret(endpoint, 1)
	if err != nil {
		t.Fatal(err)
	}
	headers := signedHeaders(t, signer, endpoint, id, signedAt, body)
	if err := testutil.VerifyWebhookSignature(secret, headers, signedAt, body); err != nil {
		t.Fatalf("a correctly signed body failed verification: %v", err)
	}
	edited := func(name, value string) http.Header {
		header := headers.Clone()
		header.Set(name, value)
		return header
	}

	for _, test := range []struct {
		name    string
		secret  string
		headers http.Header
		body    []byte
		want    error
	}{
		{"tampered body", secret, headers, append(body, ' '), testutil.ErrWebhookSignatureMismatch},
		{"another event's id", secret, edited("webhook-id", uuid.NewString()), body, testutil.ErrWebhookSignatureMismatch},
		{"wrong secret", "whsec_" + base64.StdEncoding.EncodeToString([]byte("another endpoint's key bytes")),
			headers, body, testutil.ErrWebhookSignatureMismatch},
		{"garbage signature", secret, edited("webhook-signature", "v1,zz"), body, testutil.ErrWebhookSignatureMismatch},
		{"missing timestamp", secret, edited("webhook-timestamp", ""), body, testutil.ErrWebhookSignatureMalformed},
		{"missing id", secret, edited("webhook-id", ""), body, testutil.ErrWebhookSignatureMalformed},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := testutil.VerifyWebhookSignature(
				test.secret, test.headers, signedAt, test.body,
			); !errors.Is(err, test.want) {
				t.Fatalf("verification error = %v, want %v", err, test.want)
			}
		})
	}
}

// The tolerance is the receiver's, the timestamp the sender's: moving it breaks the signature.
func TestAReceiverEnforcesTheFreshnessWindow(t *testing.T) {
	signer := testSigner(t)
	endpoint, id := uuid.New(), uuid.New()
	signedAt := time.Unix(1_700_000_000, 0).UTC()
	body := []byte(`{"id":"evt_1","type":"payout.confirmed"}`)

	secret, err := signer.EndpointSecret(endpoint, 1)
	if err != nil {
		t.Fatal(err)
	}
	headers := signedHeaders(t, signer, endpoint, id, signedAt, body)
	tolerance := testutil.WebhookSignatureTolerance

	for _, test := range []struct {
		name       string
		receivedAt time.Time
		want       error
	}{
		{"delivered now", signedAt, nil},
		{"inside the window", signedAt.Add(tolerance - time.Second), nil},
		{"receiver clock is ahead", signedAt.Add(-tolerance + time.Second), nil},
		{"replayed after the window", signedAt.Add(tolerance + time.Second), testutil.ErrWebhookSignatureExpired},
		{"replayed hours later", signedAt.Add(6 * time.Hour), testutil.ErrWebhookSignatureExpired},
		{"predated far ahead", signedAt.Add(-6 * time.Hour), testutil.ErrWebhookSignatureExpired},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := testutil.VerifyWebhookSignature(secret, headers, test.receivedAt, body); !errors.Is(err, test.want) {
				t.Fatalf("verification error = %v, want %v", err, test.want)
			}
		})
	}

	t.Run("a refreshed timestamp", func(t *testing.T) {
		later := signedAt.Add(6 * time.Hour)
		refreshed := headers.Clone()
		refreshed.Set("webhook-timestamp", strconv.FormatInt(later.Unix(), 10))
		if err := testutil.VerifyWebhookSignature(secret, refreshed, later, body); !errors.Is(err,
			testutil.ErrWebhookSignatureMismatch) {
			t.Fatalf("refreshed-timestamp error = %v, want testutil.ErrWebhookSignatureMismatch", err)
		}
	})
}

// Receivers deduplicate on the envelope id, which webhook-id carries, never on the signature.
func TestADuplicateDeliveryIsOneEvent(t *testing.T) {
	signer := testSigner(t)
	endpoint := uuid.New()
	secret, err := signer.EndpointSecret(endpoint, 1)
	if err != nil {
		t.Fatal(err)
	}
	first := time.Unix(1_700_000_000, 0).UTC()
	retry := first.Add(90 * time.Second)
	id := uuid.MustParse("3f1b0c6e-0000-4000-8000-000000000001")
	body := []byte(`{"id":"3f1b0c6e-0000-4000-8000-000000000001","type":"payout.confirmed"}`)

	recorded := map[string]int{}
	signatures := map[string]bool{}
	for _, attempt := range []time.Time{first, retry} {
		headers := signedHeaders(t, signer, endpoint, id, attempt, body)
		if err := testutil.VerifyWebhookSignature(secret, headers, attempt, body); err != nil {
			t.Fatalf("delivery attempt at %s failed verification: %v", attempt, err)
		}
		var envelope struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(body, &envelope); err != nil {
			t.Fatal(err)
		}
		if headers.Get("webhook-id") != envelope.ID {
			t.Fatalf("webhook-id %s, want the envelope id %s", headers.Get("webhook-id"), envelope.ID)
		}
		recorded[envelope.ID]++
		signatures[headers.Get("webhook-signature")] = true
	}
	if len(recorded) != 1 || recorded[id.String()] != 2 || len(signatures) != 2 {
		t.Fatalf("recorded = %v with %d signatures, want two verified deliveries of one event id signed apart",
			recorded, len(signatures))
	}

	stale := signedHeaders(t, signer, endpoint, id, first, body)
	if err := testutil.VerifyWebhookSignature(
		secret, stale, first.Add(testutil.WebhookSignatureTolerance+time.Second), body,
	); !errors.Is(err, testutil.ErrWebhookSignatureExpired) {
		t.Fatalf("replayed first attempt error = %v, want testutil.ErrWebhookSignatureExpired", err)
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
