package webhooks_test

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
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
	arrived := time.Now().UTC()
	if err := testutil.VerifyWebhookSignature(
		secret, received[0].Headers, arrived, received[0].Body,
	); err != nil {
		t.Fatalf("integrator verification rejected our signature: %v", err)
	}
	if got := received[0].Headers.Get("webhook-id"); got != eventID.String() {
		t.Fatalf("webhook-id = %q, want the event id %s", got, eventID)
	}
	if err := testutil.VerifyWebhookSignature(
		secret, received[0].Headers,
		arrived.Add(testutil.WebhookSignatureTolerance+time.Minute), received[0].Body,
	); !errors.Is(err, testutil.ErrWebhookSignatureExpired) {
		t.Fatalf("replayed delivery error = %v, want testutil.ErrWebhookSignatureExpired", err)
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
