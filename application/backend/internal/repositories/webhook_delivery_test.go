package repositories_test

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/webhooks"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type recordedWebhook struct {
	body      []byte
	headers   http.Header
	eventType string
	attempt   string
}

type webhookFixture struct {
	db       *gorm.DB
	store    *webhooks.Store
	signer   *webhooks.Signer
	worker   *webhooks.Worker
	endpoint WebhookEndpoint
	server   *httptest.Server

	mu       sync.Mutex
	received []recordedWebhook
}

func (f *webhookFixture) record(request *http.Request) {
	body, _ := io.ReadAll(request.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.received = append(f.received, recordedWebhook{
		body:      body,
		headers:   request.Header.Clone(),
		eventType: request.Header.Get("X-Fiatless-Event-Type"),
		attempt:   request.Header.Get("X-Fiatless-Attempt"),
	})
}

func (f *webhookFixture) deliveries() []recordedWebhook {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedWebhook(nil), f.received...)
}

func newWebhookFixture(t *testing.T, status func() int) *webhookFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	fixture := &webhookFixture{db: db}

	fixture.server = httptest.NewTLSServer(http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			fixture.record(request)
			writer.WriteHeader(status())
		},
	))
	t.Cleanup(fixture.server.Close)

	endpoint := WebhookEndpoint{
		ID:  uuid.New(),
		URL: fixture.server.URL, SecretVersion: 1,
		Status: models.WebhookEndpointStatusActive, CreatedBy: "webhook-test",
	}
	if err := db.Omit(clause.Associations).Create(&endpoint).Error; err != nil {
		t.Fatalf("register webhook endpoint: %v", err)
	}
	fixture.endpoint = endpoint

	store, err := webhooks.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := webhooks.NewSigner(bytes.Repeat([]byte("s"), 32))
	if err != nil {
		t.Fatal(err)
	}
	worker, err := webhooks.NewWorker(store, signer, fixture.server.Client(),
		webhooks.WorkerConfig{
			Owner: "webhook-worker-test", LeaseDuration: time.Minute,
			RequestTimeout: 5 * time.Second,
		})
	if err != nil {
		t.Fatal(err)
	}
	fixture.store, fixture.signer, fixture.worker = store, signer, worker
	return fixture
}

func (f *webhookFixture) emitEvent(t *testing.T, eventType string, payload string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if err := f.db.Exec(`
		INSERT INTO outbox_events (
			id, deduplication_key, event_type, aggregate_type,
			aggregate_id, schema_version, payload, occurred_at, available_at,
			created_at
		) VALUES (?, ?, ?, 'withdrawal', ?, 1, ?::jsonb, now(), now(), now())
	`, id, "test:"+id.String(), eventType,
		id.String(), payload).Error; err != nil {
		t.Fatalf("emit outbox event: %v", err)
	}
	return id
}

func webhookScalar(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := db.Raw(query, args...).Scan(&count).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	return count
}

func TestWebhookDeliverySignsAndDeliversOnce(t *testing.T) {
	t.Parallel()
	fixture := newWebhookFixture(t, func() int { return http.StatusOK })
	eventID := fixture.emitEvent(t, "deposit.confirmed", `{"amount":"100"}`)

	if err := fixture.worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("deliver webhook: %v", err)
	}

	received := fixture.deliveries()
	if len(received) != 1 {
		t.Fatalf("endpoint received %d requests, want 1", len(received))
	}
	if received[0].eventType != "deposit.confirmed" {
		t.Fatalf("event type header = %q", received[0].eventType)
	}
	if received[0].attempt != "1" {
		t.Fatalf("attempt header = %q, want 1", received[0].attempt)
	}

	secret, err := fixture.signer.EndpointSecret(fixture.endpoint.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	arrived := time.Now().UTC()
	if err := testutil.VerifyWebhookSignature(
		secret, received[0].headers, arrived, received[0].body,
	); err != nil {
		t.Fatalf("integrator verification rejected our signature: %v", err)
	}
	if got := received[0].headers.Get("webhook-id"); got != eventID.String() {
		t.Fatalf("webhook-id = %q, want the event id %s", got, eventID)
	}
	if err := testutil.VerifyWebhookSignature(
		secret, received[0].headers,
		arrived.Add(testutil.WebhookSignatureTolerance+time.Minute), received[0].body,
	); !errors.Is(err, testutil.ErrWebhookSignatureExpired) {
		t.Fatalf("replayed delivery error = %v, want testutil.ErrWebhookSignatureExpired", err)
	}

	if got := webhookScalar(t, fixture.db, `
		SELECT count(*) FROM webhook_deliveries
		 WHERE outbox_event_id = ? AND status = 'delivered'
		   AND last_status_code = 200 AND delivered_at IS NOT NULL
	`, eventID); got != 1 {
		t.Fatalf("delivered rows = %d, want 1", got)
	}
	if got := webhookScalar(t, fixture.db, `
		SELECT count(*) FROM outbox_events
		 WHERE id = ? AND published_at IS NOT NULL
	`, eventID); got != 1 {
		t.Fatal("event was not marked published")
	}

	if err := fixture.worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("idle pass: %v", err)
	}
	if len(fixture.deliveries()) != 1 {
		t.Fatal("a delivered webhook was sent twice")
	}
}

func TestWebhookDeliveryRetriesRejectedEndpoint(t *testing.T) {
	t.Parallel()
	fixture := newWebhookFixture(t, func() int { return http.StatusInternalServerError })
	eventID := fixture.emitEvent(t, "payout.confirmed", `{"ok":false}`)

	if err := fixture.worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("attempt webhook: %v", err)
	}
	if len(fixture.deliveries()) != 1 {
		t.Fatalf("endpoint received %d requests, want 1", len(fixture.deliveries()))
	}
	if got := webhookScalar(t, fixture.db, `
		SELECT count(*) FROM webhook_deliveries
		 WHERE outbox_event_id = ? AND status = 'pending'
		   AND attempt_count = 1 AND last_status_code = 500
		   AND last_error_code = 'endpoint_rejected'
		   AND next_attempt_at > clock_timestamp()
	`, eventID); got != 1 {
		t.Fatal("a rejected delivery was not rescheduled with backoff")
	}

	if err := fixture.worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if len(fixture.deliveries()) != 1 {
		t.Fatal("backoff did not prevent an immediate retry")
	}
}

func TestWebhookDeliveryGoneEndpointDeadLettersImmediately(t *testing.T) {
	t.Parallel()
	fixture := newWebhookFixture(t, func() int { return http.StatusGone })
	eventID := fixture.emitEvent(t, "payout.confirmed", `{"ok":false}`)

	if err := fixture.worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("attempt webhook: %v", err)
	}
	if got := webhookScalar(t, fixture.db, `
		SELECT count(*) FROM webhook_deliveries
		 WHERE outbox_event_id = ? AND status = 'failed'
		   AND attempt_count = 1 AND last_status_code = 410
		   AND last_error_code = 'endpoint_gone'
		   AND terminal_at IS NOT NULL AND lease_owner IS NULL
	`, eventID); got != 1 {
		t.Fatal("a 410 response was not dead-lettered on the first attempt with its status code recorded")
	}

	if err := fixture.worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if len(fixture.deliveries()) != 1 {
		t.Fatalf("a dead-lettered delivery was retried: endpoint saw %d requests", len(fixture.deliveries()))
	}
}

func TestWebhookDeliveryPublishesEventsWithNoEndpoints(t *testing.T) {
	t.Parallel()
	fixture := newWebhookFixture(t, func() int { return http.StatusOK })
	if err := fixture.db.Exec(`
		UPDATE webhook_endpoints
		   SET status = 'disabled', updated_at = clock_timestamp()
		 WHERE id = ?
	`, fixture.endpoint.ID).Error; err != nil {
		t.Fatal(err)
	}
	eventID := fixture.emitEvent(t, "deposit.confirmed", `{"amount":"1"}`)

	if err := fixture.worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("publish without endpoints: %v", err)
	}
	if len(fixture.deliveries()) != 0 {
		t.Fatal("a disabled endpoint received a delivery")
	}
	if got := webhookScalar(t, fixture.db, `
		SELECT count(*) FROM outbox_events
		 WHERE id = ? AND published_at IS NOT NULL
	`, eventID); got != 1 {
		t.Fatal("event with no active endpoint was not published")
	}
	if got := webhookScalar(t, fixture.db, `
		SELECT count(*) FROM webhook_deliveries WHERE outbox_event_id = ?
	`, eventID); got != 0 {
		t.Fatal("a disabled endpoint received a durable delivery row")
	}
}

// A test event reaches the one endpoint it names, whatever that endpoint chose, and no other: no fan-out reads it.
func TestATestEventReachesOnlyItsEndpoint(t *testing.T) {
	t.Parallel()
	fixture := newWebhookFixture(t, func() int { return http.StatusOK })
	testutil.MustExec(t, fixture.db, `UPDATE webhook_endpoints SET events = '{payout.failed}', updated_at = clock_timestamp()
		WHERE id = ?`, fixture.endpoint.ID)
	testutil.MustExec(t, fixture.db, `INSERT INTO webhook_endpoints (id, url, created_by) VALUES (gen_random_uuid(), ?,
		'webhook-test')`, fixture.server.URL+"/other")
	delivery, err := newExternalStore(t, fixture.db).SendWebhookTestEvent(t.Context(), fixture.endpoint.ID, "test-key")
	if err != nil {
		t.Fatalf("send the test event: %v", err)
	}
	if published := webhookScalar(t, fixture.db, `SELECT count(*) FROM outbox_events WHERE id = ? AND published_at IS NOT NULL`,
		delivery.EventID); published != 1 {
		t.Fatal("the test event was written unpublished, where a fan-out reads it")
	}
	for range 2 {
		if err := fixture.worker.ProcessNext(t.Context()); err != nil {
			t.Fatalf("run the lane: %v", err)
		}
	}
	if received := fixture.deliveries(); len(received) != 1 || received[0].eventType != "endpoint.test" {
		t.Fatalf("the endpoints got %d requests (%+v), want the test event once", len(received), received)
	}
	if deliveries := webhookScalar(t, fixture.db, `SELECT count(*) FROM webhook_deliveries WHERE outbox_event_id = ?`,
		delivery.EventID); deliveries != 1 {
		t.Fatalf("the test event has %d deliveries, want its endpoint's alone", deliveries)
	}
	if delivered := webhookScalar(t, fixture.db, `SELECT count(*) FROM webhook_deliveries WHERE id = ? AND status = 'delivered'`,
		delivery.ID); delivered != 1 {
		t.Fatal("the test event's delivery did not end delivered")
	}
}
