package repositories_test

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
	signature string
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
		signature: request.Header.Get(webhooks.SignatureHeader),
		eventType: request.Header.Get("X-Fiatless-Event-Type"),
		attempt:   request.Header.Get("X-Fiatless-Attempt"),
	})
}

func (f *webhookFixture) deliveries() []recordedWebhook {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedWebhook(nil), f.received...)
}

// newWebhookFixture registers one endpoint pointing at a live TLS test server
// whose response status the test controls.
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
		ID: uuid.New(), ProjectID: outboundDefaultProjectID,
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
			id, project_id, deduplication_key, event_type, aggregate_type,
			aggregate_id, schema_version, payload, occurred_at, available_at,
			created_at
		) VALUES (?, ?, ?, ?, 'withdrawal', ?, 1, ?::jsonb, now(), now(), now())
	`, id, outboundDefaultProjectID, "test:"+id.String(), eventType,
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

// TestWebhookDeliverySignsAndDeliversOnce proves the whole path: an outbox
// event fans out to the registered endpoint, is POSTed with a signature the
// integrator can verify, and is recorded delivered exactly once.
func TestWebhookDeliverySignsAndDeliversOnce(t *testing.T) {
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

	// The integrator's verification must accept our signature.
	secret, err := fixture.signer.EndpointSecret(fixture.endpoint.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	// Verified the way a receiver verifies: against its OWN clock at the moment
	// the request arrived, with the freshness window read out of the signature.
	arrived := time.Now().UTC()
	if err := testutil.VerifyWebhookSignature(
		secret, received[0].signature, arrived, received[0].body,
	); err != nil {
		t.Fatalf("integrator verification rejected our signature: %v", err)
	}
	// The same captured request, replayed past the window, is refused — which is
	// what makes the window enforceable by the receiver rather than asserted by
	// us. Nothing about the request changes; only the receiver's clock does.
	if err := testutil.VerifyWebhookSignature(
		secret, received[0].signature,
		arrived.Add(webhooks.FreshnessWindow+time.Minute), received[0].body,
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

	// A second pass has nothing to do and must not re-deliver.
	if err := fixture.worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("idle pass: %v", err)
	}
	if len(fixture.deliveries()) != 1 {
		t.Fatal("a delivered webhook was sent twice")
	}
}

// TestWebhookDeliveryRetriesRejectedEndpoint proves a failing endpoint is
// rescheduled with backoff rather than dropped or hot-looped.
func TestWebhookDeliveryRetriesRejectedEndpoint(t *testing.T) {
	fixture := newWebhookFixture(t, func() int { return http.StatusInternalServerError })
	eventID := fixture.emitEvent(t, "withdrawal.confirmed", `{"ok":false}`)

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

	// The backoff must actually hold the next attempt back.
	if err := fixture.worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if len(fixture.deliveries()) != 1 {
		t.Fatal("backoff did not prevent an immediate retry")
	}
}

// TestWebhookDeliveryGoneEndpointDeadLettersImmediately proves an HTTP 410
// dead-letters on the FIRST attempt, with the endpoint's real status code
// recorded. The prior code passed MaxAttempts where the status code belongs —
// outside the 100-599 range nothing was stored — while the terminal decision
// kept reading the attempt count, so the first 410 was silently retried.
func TestWebhookDeliveryGoneEndpointDeadLettersImmediately(t *testing.T) {
	fixture := newWebhookFixture(t, func() int { return http.StatusGone })
	eventID := fixture.emitEvent(t, "withdrawal.confirmed", `{"ok":false}`)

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

	// Dead means dead: no further requests reach the endpoint.
	if err := fixture.worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if len(fixture.deliveries()) != 1 {
		t.Fatalf("a dead-lettered delivery was retried: endpoint saw %d requests", len(fixture.deliveries()))
	}
}

// TestWebhookDeliveryPublishesEventsWithNoEndpoints proves the outbox cannot
// grow without bound when a project has registered nobody.
func TestWebhookDeliveryPublishesEventsWithNoEndpoints(t *testing.T) {
	fixture := newWebhookFixture(t, func() int { return http.StatusOK })
	if err := fixture.db.Exec(`
		UPDATE webhook_endpoints
		   SET status = 'disabled', disabled_reason_code = 'test_disabled',
		       updated_at = clock_timestamp()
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

// TestWebhookDeliveryIsolatesProjects proves one project's event can never be
// delivered to another project's endpoint.
func TestWebhookDeliveryIsolatesProjects(t *testing.T) {
	fixture := newWebhookFixture(t, func() int { return http.StatusOK })
	foreignProject := uuid.New()
	if err := fixture.db.Exec(`
		INSERT INTO projects (id, name, slug, status, created_at, updated_at)
		VALUES (?, 'foreign', ?, 'active', now(), now())
	`, foreignProject, "foreign-"+foreignProject.String()[:8]).Error; err != nil {
		t.Fatalf("seed foreign project: %v", err)
	}

	err := fixture.db.Exec(`
		INSERT INTO webhook_deliveries (
			id, outbox_event_id, webhook_endpoint_id, project_id,
			status, attempt_count, next_attempt_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'pending', 0, now(), now(), now())
	`, uuid.New(), fixture.emitEvent(t, "deposit.confirmed", `{}`),
		fixture.endpoint.ID, foreignProject).Error
	if err == nil {
		t.Fatal("a cross-project webhook delivery was accepted")
	}
	// validate_new_webhook_delivery checks the event's own project before it
	// checks the endpoint's, and the event above belongs to the original
	// project, not foreignProject -- so this must be the event-project mismatch
	// specifically, not, say, the composite FK on (endpoint_id, project_id)
	// (which the trigger never lets the row reach) or the endpoint check below.
	if !strings.Contains(err.Error(), "webhook delivery must belong to its event project") {
		t.Fatalf("insert was refused for the wrong reason: %v", err)
	}
}
