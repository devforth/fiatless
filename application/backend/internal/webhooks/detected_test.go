package webhooks_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	"fiatless/internal/webhooks"
)

// The older build's lease recovery, verbatim: it put every expired lease back to pending, the last attempt's too.
const olderBuildLeaseRecovery = `
	UPDATE webhook_deliveries
	   SET status = 'pending', next_attempt_at = clock_timestamp(),
	       lease_owner = NULL, lease_acquired_at = NULL,
	       lease_expires_at = NULL,
	       last_error_code = 'delivery_lease_expired',
	       updated_at = clock_timestamp()
	 WHERE status = 'delivering'
	   AND lease_expires_at <= clock_timestamp()`

// Answers in arrival order; refused types get a 500.
type recordingMerchant struct {
	*httptest.Server
	mu      sync.Mutex
	arrived []string
	refuse  atomic.Value
}

func newRecordingMerchant(t *testing.T) *recordingMerchant {
	t.Helper()
	m := &recordingMerchant{}
	m.refuse.Store("")
	m.Server = httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		kind := request.Header.Get("X-Fiatless-Event-Type")
		if kind == m.refuse.Load().(string) {
			writer.WriteHeader(http.StatusInternalServerError)
			return
		}
		m.mu.Lock()
		m.arrived = append(m.arrived, request.URL.Path+" "+kind)
		m.mu.Unlock()
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(m.Close)
	return m
}

func (m *recordingMerchant) received() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.arrived...)
}

// One of a payment's events, a millisecond after the last, as the outbox orders them.
func emitPaymentEvent(t *testing.T, db *gorm.DB, payment uuid.UUID, eventType string) {
	t.Helper()
	testutil.MustExec(t, db, `
		INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id, schema_version,
		                           payload, occurred_at, available_at, created_at)
		VALUES (gen_random_uuid(), ?, ?, 'chain_transaction', ?, 1, '{"fixture": true}', clock_timestamp(),
		        clock_timestamp(), clock_timestamp())`,
		"test:"+eventType+":"+uuid.NewString(), eventType, payment.String())
}

func runLane(t *testing.T, worker *webhooks.Worker) {
	t.Helper()
	if err := worker.ProcessNext(context.Background()); err != nil {
		t.Fatalf("the run: %v", err)
	}
}

func deliveryStatuses(t *testing.T, db *gorm.DB, eventType string) []string {
	t.Helper()
	var statuses []string
	if err := db.Raw(`
		SELECT delivery.status FROM webhook_deliveries AS delivery
		  JOIN outbox_events AS event ON event.id = delivery.outbox_event_id
		 WHERE event.event_type = ? ORDER BY event.occurred_at, delivery.created_at`, eventType).
		Scan(&statuses).Error; err != nil {
		t.Fatal(err)
	}
	return statuses
}

// A detection whose payment confirmed or reverted before it went out is never sent: queued behind the outcome, or
// waiting out a retry when the outcome is delivered.
func TestADetectionItsPaymentsOutcomeOvertookIsNeverSent(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	m := newRecordingMerchant(t)
	testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url, created_by) VALUES (gen_random_uuid(), ?, 'test')`,
		m.URL+"/a")
	worker, _ := newLane(t, db, &merchant{Server: m.Server})

	queued, reverted, retried := uuid.New(), uuid.New(), uuid.New()
	emitPaymentEvent(t, db, queued, webhooks.DetectedEvent)
	emitPaymentEvent(t, db, queued, "transaction.confirmed")
	emitPaymentEvent(t, db, reverted, webhooks.DetectedEvent)
	emitPaymentEvent(t, db, reverted, "transaction.reverted")
	runLane(t, worker)
	if got, want := slices.Sorted(slices.Values(m.received())), []string{"/a transaction.confirmed",
		"/a transaction.reverted"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("the merchant got %v, want only the outcomes %v", got, want)
	}
	if got := deliveryStatuses(t, db, webhooks.DetectedEvent); !reflect.DeepEqual(got, []string{"superseded", "superseded"}) {
		t.Fatalf("the overtaken detections ended %v, want superseded", got)
	}

	m.refuse.Store(webhooks.DetectedEvent)
	emitPaymentEvent(t, db, retried, webhooks.DetectedEvent)
	runLane(t, worker)
	m.refuse.Store("")
	emitPaymentEvent(t, db, retried, "transaction.confirmed")
	runLane(t, worker)
	testutil.MustExec(t, db, `UPDATE webhook_deliveries SET next_attempt_at = clock_timestamp() WHERE status = 'pending'`)
	runLane(t, worker)
	if got := m.received(); len(got) != 3 || got[2] != "/a transaction.confirmed" {
		t.Fatalf("the merchant got %v, want the retried detection never sent after its confirmation", got)
	}
	if superseded := scalar(t, db, `SELECT count(*) FROM webhook_deliveries WHERE status = 'superseded'
		AND terminal_at IS NOT NULL AND delivered_at IS NULL AND last_error_code = 'endpoint_rejected'
		AND attempt_count = 1`); superseded != 1 {
		t.Fatalf("%d retried detections ended superseded with their one attempt and its refusal kept, want 1", superseded)
	}
	if unspent := scalar(t, db, `SELECT count(*) FROM webhook_deliveries WHERE status = 'superseded'
		AND attempt_count = 0 AND last_attempt_at IS NULL`); unspent != 2 {
		t.Fatalf("%d of the queued detections ended superseded without an attempt, want 2", unspent)
	}

	// Its own payment's outcome only: a detection of another payment still goes out.
	alone := uuid.New()
	emitPaymentEvent(t, db, alone, webhooks.DetectedEvent)
	runLane(t, worker)
	if got := m.received(); got[len(got)-1] != "/a "+webhooks.DetectedEvent {
		t.Fatalf("the merchant got %v, want a detection with no outcome yet sent", got)
	}

	store, err := repositories.NewSQLExternalAPIStore(db, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var superseded uuid.UUID
	if err := db.Raw(`SELECT id FROM webhook_deliveries WHERE status = 'superseded' LIMIT 1`).Row().
		Scan(&superseded); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ReplayWebhookDelivery(t.Context(), superseded, "test"); !errors.Is(err,
		repositories.ErrExternalAPIConflict) {
		t.Fatalf("replaying a superseded detection = %v, want a conflict", err)
	}
}

// One replica sends a payment's detection to a slow endpoint while the payment confirms; another replica's
// confirmation waits for that answer, so the detection never arrives after it.
func TestAConfirmationWaitsForItsDetectionInFlightFromAnotherReplica(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	gate, inside := make(chan struct{}), make(chan struct{}, 1)
	var mu sync.Mutex
	var answered []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		kind := request.Header.Get("X-Fiatless-Event-Type")
		if kind == webhooks.DetectedEvent {
			inside <- struct{}{}
			<-gate
		}
		mu.Lock()
		answered = append(answered, kind)
		mu.Unlock()
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	})
	testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url, created_by) VALUES (gen_random_uuid(), ?, 'test')`,
		server.URL+"/a")
	first, _ := newLane(t, db, &merchant{Server: server})
	second, _ := newLane(t, db, &merchant{Server: server})

	payment := uuid.New()
	emitPaymentEvent(t, db, payment, webhooks.DetectedEvent)
	sending := make(chan error, 1)
	go func() { sending <- first.ProcessNext(context.Background()) }()
	<-inside
	emitPaymentEvent(t, db, payment, "transaction.confirmed")
	confirming := make(chan error, 1)
	go func() { confirming <- second.ProcessNext(context.Background()) }()
	select {
	case err := <-confirming:
		t.Fatalf("the other replica finished its run (err %v) while the detection was still being answered", err)
	case <-time.After(time.Second):
	}
	close(gate)
	for _, done := range []chan error{sending, confirming} {
		if err := <-done; err != nil {
			t.Fatalf("a run: %v", err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{webhooks.DetectedEvent, "transaction.confirmed"}; !reflect.DeepEqual(answered, want) {
		t.Fatalf("the endpoint answered %v, want %v", answered, want)
	}
}

// A reorg took back a confirmed payment and the next fork included it again: the retried reversal goes out while the
// next generation's detection is still being answered, never held behind it.
func TestAnOlderOutcomeIsNotHeldBehindTheNextGenerationsDetection(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	gate, inside := make(chan struct{}), make(chan struct{}, 1)
	var refuse atomic.Bool
	var mu sync.Mutex
	var answered []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		kind := request.Header.Get("X-Fiatless-Event-Type")
		if kind == "transaction.reverted" && refuse.Load() {
			writer.WriteHeader(http.StatusInternalServerError)
			return
		}
		if kind == webhooks.DetectedEvent {
			inside <- struct{}{}
			<-gate
		}
		mu.Lock()
		answered = append(answered, kind)
		mu.Unlock()
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	})
	testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url, created_by) VALUES (gen_random_uuid(), ?, 'test')`,
		server.URL+"/a")
	first, _ := newLane(t, db, &merchant{Server: server})
	second, _ := newLane(t, db, &merchant{Server: server})

	payment := uuid.New()
	emitPaymentEvent(t, db, payment, "transaction.confirmed")
	emitPaymentEvent(t, db, payment, "transaction.reverted")
	refuse.Store(true)
	runLane(t, first)
	refuse.Store(false)
	emitPaymentEvent(t, db, payment, webhooks.DetectedEvent)
	sending := make(chan error, 1)
	go func() { sending <- first.ProcessNext(context.Background()) }()
	<-inside
	testutil.MustExec(t, db, `UPDATE webhook_deliveries SET next_attempt_at = clock_timestamp() WHERE status = 'pending'`)
	reverting := make(chan error, 1)
	go func() { reverting <- second.ProcessNext(context.Background()) }()
	select {
	case err := <-reverting:
		if err != nil {
			t.Fatalf("the reversal's run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the retried reversal waited for the next generation's detection")
	}
	close(gate)
	if err := <-sending; err != nil {
		t.Fatalf("the detection's run: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"transaction.confirmed", "transaction.reverted", webhooks.DetectedEvent}; !reflect.DeepEqual(
		answered, want) {
		t.Fatalf("the endpoint answered %v, want %v", answered, want)
	}
}

// payments.md's credit rule in every arrival order of a payment a reorg took back and the next fork included again:
// the credit is always what the newest event received says, so a payment that only waits is never left credited.
func TestTheCreditRuleLeavesNoWaitingPaymentCredited(t *testing.T) {
	raw, err := os.ReadFile("../../../frontend/docs-site/payments.md")
	if err != nil {
		t.Fatal(err)
	}
	if rule := "On `transaction.detected`, set each amount to 0"; !strings.Contains(
		strings.Join(strings.Fields(string(raw)), " "), rule) {
		t.Fatalf("payments.md no longer says %q", rule)
	}
	// Generation, then time; the amount is what the install has credited once the event is written.
	type event struct {
		kind               string
		generation, at, of int
	}
	events := []event{{"transaction.confirmed", 1, 1, 25}, {"transaction.reverted", 2, 2, 0},
		{webhooks.DetectedEvent, 3, 3, 0}, {"transaction.confirmed", 3, 4, 25}}
	var arrive func(order []int, left []int)
	arrive = func(order []int, left []int) {
		if len(left) == 0 {
			credit, last, newest := 0, event{}, 0
			for received, index := range order {
				e := events[index]
				newest = max(newest, index)
				if e.generation > last.generation || e.generation == last.generation && e.at > last.at {
					last = e
					switch e.kind {
					case "transaction.confirmed":
						credit = e.of
					default:
						credit = 0
					}
				}
				if credit != events[newest].of {
					t.Errorf("arrival order %v: credit %d after %d events, want %d", order, credit, received+1,
						events[newest].of)
					return
				}
			}
			return
		}
		for i := range left {
			arrive(append(slices.Clone(order), left[i]), slices.Delete(slices.Clone(left), i, i+1))
		}
	}
	arrive(nil, []int{0, 1, 2, 3})
}

// The schema lets only a detection end unsent: a confirmation's delivery refuses it, naming why.
func TestOnlyADetectionCanEndSuperseded(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url, created_by) VALUES (gen_random_uuid(), ?, 'test')`,
		"https://merchant.example.com/a")
	payment := uuid.New()
	emitPaymentEvent(t, db, payment, "transaction.confirmed")
	emitPaymentEvent(t, db, payment, webhooks.DetectedEvent)
	testutil.MustExec(t, db, `UPDATE outbox_events SET published_at = clock_timestamp()`)
	testutil.MustExec(t, db, `
		INSERT INTO webhook_deliveries (id, outbox_event_id, webhook_endpoint_id, status, attempt_count,
		                                next_attempt_at, replay_generation, created_at, updated_at)
		SELECT gen_random_uuid(), event.id, endpoint.id, 'pending', 0, clock_timestamp(), 0, clock_timestamp(),
		       clock_timestamp()
		  FROM outbox_events AS event CROSS JOIN webhook_endpoints AS endpoint`)
	supersede := func(eventType string) error {
		return db.Exec(`
			UPDATE webhook_deliveries AS delivery
			   SET status = 'superseded', next_attempt_at = NULL, terminal_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			  FROM outbox_events AS event
			 WHERE event.id = delivery.outbox_event_id AND event.event_type = ?`, eventType).Error
	}
	var refused *pgconn.PgError
	if err := supersede("transaction.confirmed"); !errors.As(err, &refused) || refused.Code != "23514" ||
		refused.Message != "only a transaction.detected delivery can be superseded" {
		t.Fatalf("superseding a confirmation's delivery = %v, want the schema's refusal", err)
	}
	if err := supersede(webhooks.DetectedEvent); err != nil {
		t.Fatalf("supersede the detection's delivery: %v", err)
	}
}

// An endpoint registered without transaction.detected gets every other event, and its payment's outcome.
func TestAnEndpointThatLeavesOutDetectionsGetsNone(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	m := newRecordingMerchant(t)
	testutil.MustExec(t, db, `
		INSERT INTO webhook_endpoints (id, url, created_by, transaction_detected)
		VALUES (gen_random_uuid(), ?, 'test', true), (gen_random_uuid(), ?, 'test', false)`, m.URL+"/all", m.URL+"/quiet")
	worker, _ := newLane(t, db, &merchant{Server: m.Server})
	payment := uuid.New()
	emitPaymentEvent(t, db, payment, webhooks.DetectedEvent)
	runLane(t, worker)
	emitPaymentEvent(t, db, payment, "transaction.confirmed")
	runLane(t, worker)
	if got, want := slices.Sorted(slices.Values(m.received())), []string{"/all transaction.confirmed",
		"/all transaction.detected", "/quiet transaction.confirmed"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("the merchant got %v, want %v", got, want)
	}
}

// What an older build, running beside this one, strands at its last attempt is dead-lettered, and replay sends it.
func TestTheLaneDeadLettersWhatAnOlderBuildStrandsBesideIt(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	m := newRecordingMerchant(t)
	registerEndpoints(t, db, &merchant{Server: m.Server}, "/a")
	emitEvents(t, db, 1)
	testutil.MustExec(t, db, `UPDATE outbox_events SET published_at = clock_timestamp()`)
	testutil.MustExec(t, db, `
		INSERT INTO webhook_deliveries (id, outbox_event_id, webhook_endpoint_id, status, attempt_count, max_attempts,
		                                next_attempt_at, replay_generation, created_at, updated_at)
		SELECT gen_random_uuid(), event.id, endpoint.id, 'pending', 0, 1, clock_timestamp(), 0, clock_timestamp(),
		       clock_timestamp()
		  FROM outbox_events AS event CROSS JOIN webhook_endpoints AS endpoint`)
	// The older build's claim on its last attempt, then its replica stopped and the lease ran out.
	testutil.MustExec(t, db, `
		UPDATE webhook_deliveries
		   SET status = 'delivering', attempt_count = 1, lease_fencing_token = 1, lease_owner = 'older-build',
		       lease_acquired_at = clock_timestamp() - interval '2 minutes',
		       lease_expires_at = clock_timestamp() - interval '1 minute', last_attempt_at = clock_timestamp(),
		       next_attempt_at = NULL, updated_at = clock_timestamp()`)
	testutil.MustExec(t, db, olderBuildLeaseRecovery)
	if stranded := scalar(t, db, `SELECT count(*) FROM webhook_deliveries
		WHERE status = 'pending' AND attempt_count >= max_attempts`); stranded != 1 {
		t.Fatalf("the older build stranded %d deliveries, want the fixture's 1", stranded)
	}

	worker, _ := newLane(t, db, &merchant{Server: m.Server})
	runLane(t, worker)
	var failed uuid.UUID
	if err := db.Raw(`SELECT id FROM webhook_deliveries WHERE status = 'failed' AND terminal_at IS NOT NULL
		AND next_attempt_at IS NULL AND last_error_code = 'delivery_lease_expired'`).Row().Scan(&failed); err != nil {
		t.Fatalf("the stranded delivery was not dead-lettered: %v", err)
	}
	store, err := repositories.NewSQLExternalAPIStore(db, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ReplayWebhookDelivery(t.Context(), failed, "operator"); err != nil {
		t.Fatalf("replay the dead-lettered delivery: %v", err)
	}
	runLane(t, worker)
	if got := m.received(); len(got) != 1 {
		t.Fatalf("the merchant got %v after the replay, want the stranded event once", got)
	}
}
