package repositories_test

import (
	"net/http"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A test event reaches the one endpoint it names, whatever that endpoint chose, and no other: no fan-out reads it.
func TestATestEventReachesOnlyItsEndpoint(t *testing.T) {
	t.Parallel()
	fixture := testutil.NewWebhookFixture(t, func() int { return http.StatusOK })
	testutil.MustExec(t, fixture.DB, `UPDATE webhook_endpoints SET events = '{payout.failed}', updated_at = clock_timestamp()
		WHERE id = ?`, fixture.Endpoint.ID)
	testutil.MustExec(t, fixture.DB, `INSERT INTO webhook_endpoints (id, url) VALUES (gen_random_uuid(), ?)`, fixture.Server.URL+"/other")
	delivery, err := repositoriestest.NewExternalStore(t, fixture.DB).SendWebhookTestEvent(t.Context(), fixture.Endpoint.ID, "test-key")
	if err != nil {
		t.Fatalf("send the test event: %v", err)
	}
	if published := testutil.WebhookScalar(t, fixture.DB, `SELECT count(*) FROM outbox_events WHERE id = ? AND published_at IS NOT NULL`,
		delivery.EventID); published != 1 {
		t.Fatal("the test event was written unpublished, where a fan-out reads it")
	}
	for range 2 {
		if err := fixture.Worker.ProcessNext(t.Context()); err != nil {
			t.Fatalf("run the lane: %v", err)
		}
	}
	if received := fixture.Deliveries(); len(received) != 1 || received[0].EventType != "endpoint.test" {
		t.Fatalf("the endpoints got %d requests (%+v), want the test event once", len(received), received)
	}
	if deliveries := testutil.WebhookScalar(t, fixture.DB, `SELECT count(*) FROM webhook_deliveries WHERE outbox_event_id = ?`,
		delivery.EventID); deliveries != 1 {
		t.Fatalf("the test event has %d deliveries, want its endpoint's alone", deliveries)
	}
	if delivered := testutil.WebhookScalar(t, fixture.DB, `SELECT count(*) FROM webhook_deliveries WHERE id = ? AND status = 'delivered'`,
		delivery.ID); delivered != 1 {
		t.Fatal("the test event's delivery did not end delivered")
	}
}
