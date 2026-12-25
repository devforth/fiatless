package webhooks_test

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/webhooks"
)

func TestWebhookDeliverySignsAndDeliversOnce(t *testing.T) {
	t.Parallel()
	fixture := testutil.NewWebhookFixture(t, func() int { return http.StatusOK })
	eventID := fixture.EmitEvent(t, "deposit.confirmed", `{"amount":"100"}`)

	if err := fixture.Worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("deliver webhook: %v", err)
	}

	received := fixture.Deliveries()
	if len(received) != 1 {
		t.Fatalf("endpoint received %d requests, want 1", len(received))
	}
	if received[0].EventType != "deposit.confirmed" {
		t.Fatalf("event type header = %q", received[0].EventType)
	}
	if received[0].Attempt != "1" {
		t.Fatalf("attempt header = %q, want 1", received[0].Attempt)
	}

	secret, err := fixture.Signer.EndpointSecret(fixture.Endpoint.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyWithTheLibrary(secret, received[0].Headers, received[0].Body); err != nil {
		t.Fatalf("integrator verification rejected our signature: %v", err)
	}
	if got := received[0].Headers.Get("webhook-id"); got != eventID.String() {
		t.Fatalf("webhook-id = %q, want the event id %s", got, eventID)
	}

	if got := testutil.WebhookScalar(t, fixture.DB, `
		SELECT count(*) FROM webhook_deliveries
		 WHERE outbox_event_id = ? AND status = 'delivered'
		   AND last_status_code = 200 AND terminal_at IS NOT NULL
	`, eventID); got != 1 {
		t.Fatalf("delivered rows = %d, want 1", got)
	}
	if got := testutil.WebhookScalar(t, fixture.DB, `
		SELECT count(*) FROM outbox_events
		 WHERE id = ? AND published_at IS NOT NULL
	`, eventID); got != 1 {
		t.Fatal("event was not marked published")
	}

	if err := fixture.Worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("idle pass: %v", err)
	}
	if len(fixture.Deliveries()) != 1 {
		t.Fatal("a delivered webhook was sent twice")
	}
}

func TestWebhookDeliveryRetriesRejectedEndpoint(t *testing.T) {
	t.Parallel()
	fixture := testutil.NewWebhookFixture(t, func() int { return http.StatusInternalServerError })
	eventID := fixture.EmitEvent(t, "payout.confirmed", `{"ok":false}`)

	if err := fixture.Worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("attempt webhook: %v", err)
	}
	if len(fixture.Deliveries()) != 1 {
		t.Fatalf("endpoint received %d requests, want 1", len(fixture.Deliveries()))
	}
	if got := testutil.WebhookScalar(t, fixture.DB, `
		SELECT count(*) FROM webhook_deliveries
		 WHERE outbox_event_id = ? AND status = 'pending'
		   AND attempt_count = 1 AND last_status_code = 500
		   AND last_error_code = 'endpoint_rejected'
		   AND next_attempt_at > clock_timestamp()
	`, eventID); got != 1 {
		t.Fatal("a rejected delivery was not rescheduled with backoff")
	}

	if err := fixture.Worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if len(fixture.Deliveries()) != 1 {
		t.Fatal("backoff did not prevent an immediate retry")
	}
}

func TestWebhookDeliveryGoneEndpointDeadLettersImmediately(t *testing.T) {
	t.Parallel()
	fixture := testutil.NewWebhookFixture(t, func() int { return http.StatusGone })
	eventID := fixture.EmitEvent(t, "payout.confirmed", `{"ok":false}`)

	if err := fixture.Worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("attempt webhook: %v", err)
	}
	if got := testutil.WebhookScalar(t, fixture.DB, `
		SELECT count(*) FROM webhook_deliveries
		 WHERE outbox_event_id = ? AND status = 'failed'
		   AND attempt_count = 1 AND last_status_code = 410
		   AND last_error_code = 'endpoint_gone'
		   AND terminal_at IS NOT NULL AND lease_expires_at IS NULL
	`, eventID); got != 1 {
		t.Fatal("a 410 response was not dead-lettered on the first attempt with its status code recorded")
	}

	if err := fixture.Worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if len(fixture.Deliveries()) != 1 {
		t.Fatalf("a dead-lettered delivery was retried: endpoint saw %d requests", len(fixture.Deliveries()))
	}
}

// A worker whose claim another one took dead-letters nothing, out of attempts or refused for good; the claim that holds
// the delivery does.
func TestOnlyTheClaimThatHoldsADeliveryDeadLettersIt(t *testing.T) {
	t.Parallel()
	fixture := testutil.NewWebhookFixture(t, func() int { return http.StatusOK })
	eventID := fixture.EmitEvent(t, "payout.confirmed", `{"ok":true}`)
	if _, err := fixture.Store.FanOut(t.Context(), 10); err != nil {
		t.Fatal(err)
	}
	claims, err := fixture.Store.ClaimDue(t.Context(), time.Minute, fixture.Endpoint.ID, 1)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claimed %d deliveries, %v; want one", len(claims), err)
	}
	last := claims[0]
	last.AttemptCount = last.MaxAttempts
	stale := last
	stale.FencingToken--
	for name, end := range map[string]func(webhooks.Claim) error{
		"out of attempts": func(claim webhooks.Claim) error {
			return fixture.Store.MarkAttemptFailed(t.Context(), claim, http.StatusBadGateway, "endpoint_rejected")
		},
		"refused for good": func(claim webhooks.Claim) error {
			return fixture.Store.MarkPermanentlyFailed(t.Context(), claim, http.StatusBadGateway, "endpoint_rejected")
		},
	} {
		if err := end(stale); !errors.Is(err, webhooks.ErrDeliveryLost) {
			t.Fatalf("%s on a claim another worker took = %v, want %v", name, err, webhooks.ErrDeliveryLost)
		}
	}
	if err := fixture.Store.MarkAttemptFailed(t.Context(), last, http.StatusBadGateway, "endpoint_rejected"); err != nil {
		t.Fatal(err)
	}
	if got := testutil.WebhookScalar(t, fixture.DB, `
		SELECT count(*) FROM webhook_deliveries
		 WHERE outbox_event_id = ? AND status = 'failed' AND last_status_code = 502
		   AND last_error_code = 'endpoint_rejected' AND terminal_at IS NOT NULL AND lease_expires_at IS NULL`,
		eventID); got != 1 {
		t.Fatal("the last attempt of the claim that holds the delivery did not dead-letter it")
	}
}

// A claim writes a result only while it holds the delivery: once its lease ran out, another claim took the delivery or
// it ended, every result is refused and the row stays as it was.
func TestAResultIsWrittenOnlyByTheClaimThatHoldsTheDelivery(t *testing.T) {
	t.Parallel()
	fixture := testutil.NewWebhookFixture(t, func() int { return http.StatusOK })
	fixture.EmitEvent(t, "payout.confirmed", `{"ok":true}`)
	store, err := webhooks.NewStore(testutil.RuntimeRoleDB(t, fixture.DB))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.FanOut(t.Context(), 10); err != nil {
		t.Fatal(err)
	}
	claimFor := func(lease time.Duration) webhooks.Claim {
		t.Helper()
		claims, err := store.ClaimDue(t.Context(), lease, fixture.Endpoint.ID, 1)
		if err != nil || len(claims) != 1 {
			t.Fatalf("claimed %d deliveries, %v; want one", len(claims), err)
		}
		return claims[0]
	}
	row := func() string {
		t.Helper()
		var text string
		if err := fixture.DB.Raw(`SELECT to_jsonb(delivery)::text FROM webhook_deliveries AS delivery`).
			Scan(&text).Error; err != nil {
			t.Fatal(err)
		}
		return text
	}
	requireLost := func(after string, claim webhooks.Claim) {
		t.Helper()
		before := row()
		for result, write := range map[string]func() error{
			"delivered": func() error { return store.MarkDelivered(t.Context(), claim, http.StatusOK) },
			"retried": func() error {
				return store.MarkAttemptFailed(t.Context(), claim, http.StatusBadGateway, "endpoint_rejected")
			},
			"failed": func() error {
				return store.MarkPermanentlyFailed(t.Context(), claim, http.StatusBadGateway, "endpoint_rejected")
			},
		} {
			if err := write(); !errors.Is(err, webhooks.ErrDeliveryLost) {
				t.Errorf("%s, the result %q = %v, want %v", after, result, err, webhooks.ErrDeliveryLost)
			}
			if now := row(); now != before {
				t.Fatalf("%s, the result %q changed the delivery from %s to %s", after, result, before, now)
			}
		}
	}

	lost := claimFor(time.Microsecond)
	if err := store.RecoverExpired(t.Context()); err != nil {
		t.Fatal(err)
	}
	requireLost("its lease ran out", lost)
	holder := claimFor(time.Minute)
	requireLost("another claim took the delivery", lost)
	if err := store.MarkDelivered(t.Context(), holder, http.StatusOK); err != nil {
		t.Fatalf("the claim that holds the delivery: %v", err)
	}
	requireLost("the delivery ended", holder)
}

func TestWebhookDeliveryPublishesEventsWithNoEndpoints(t *testing.T) {
	t.Parallel()
	fixture := testutil.NewWebhookFixture(t, func() int { return http.StatusOK })
	if err := fixture.DB.Exec(`
		UPDATE webhook_endpoints
		   SET status = 'disabled', updated_at = clock_timestamp()
		 WHERE id = ?
	`, fixture.Endpoint.ID).Error; err != nil {
		t.Fatal(err)
	}
	eventID := fixture.EmitEvent(t, "deposit.confirmed", `{"amount":"1"}`)

	if err := fixture.Worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("publish without endpoints: %v", err)
	}
	if len(fixture.Deliveries()) != 0 {
		t.Fatal("a disabled endpoint received a delivery")
	}
	if got := testutil.WebhookScalar(t, fixture.DB, `
		SELECT count(*) FROM outbox_events
		 WHERE id = ? AND published_at IS NOT NULL
	`, eventID); got != 1 {
		t.Fatal("event with no active endpoint was not published")
	}
	if got := testutil.WebhookScalar(t, fixture.DB, `
		SELECT count(*) FROM webhook_deliveries WHERE outbox_event_id = ?
	`, eventID); got != 0 {
		t.Fatal("a disabled endpoint received a durable delivery row")
	}
}
