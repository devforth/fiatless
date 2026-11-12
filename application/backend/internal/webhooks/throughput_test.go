package webhooks_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"fiatless/internal/testutil"
	"fiatless/internal/webhooks"
)

// One TLS merchant; each endpoint is a path. A gated path answers once its gate closes.
type merchant struct {
	*httptest.Server
	delay    atomic.Int64
	mu       sync.Mutex
	received map[string]int
	inFlight map[string]int
	peak     map[string]int
	gates    map[string]chan struct{}
}

func newMerchant(t *testing.T, delay time.Duration, gated ...string) *merchant {
	t.Helper()
	m := &merchant{received: map[string]int{}, inFlight: map[string]int{}, peak: map[string]int{},
		gates: map[string]chan struct{}{}}
	m.delay.Store(int64(delay))
	for _, path := range gated {
		m.gates[path] = make(chan struct{})
	}
	m.Server = httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		path := request.URL.Path
		m.mu.Lock()
		m.inFlight[path]++
		m.peak[path] = max(m.peak[path], m.inFlight[path])
		gate := m.gates[path]
		m.mu.Unlock()
		if gate != nil {
			<-gate
		}
		time.Sleep(time.Duration(m.delay.Load()))
		m.mu.Lock()
		m.inFlight[path]--
		m.received[path]++
		m.mu.Unlock()
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(m.Close)
	t.Cleanup(func() { m.open(gated...) })
	return m
}

func (m *merchant) open(paths ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, path := range paths {
		if gate := m.gates[path]; gate != nil {
			close(gate)
			delete(m.gates, path)
		}
	}
}

func (m *merchant) count(path string) (received, peak int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.received[path], m.peak[path]
}

// Endpoints in id order, one per path.
func registerEndpoints(t *testing.T, db *gorm.DB, m *merchant, paths ...string) {
	t.Helper()
	for index, path := range paths {
		testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url, created_by) VALUES (?, ?, 'throughput-test')`,
			uuid.MustParse(fmt.Sprintf("00000000-0000-4000-8000-%012d", index+1)), m.URL+path)
	}
}

func emitEvents(t *testing.T, db *gorm.DB, n int) {
	t.Helper()
	testutil.MustExec(t, db, `
		INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id, schema_version,
		                           payload, occurred_at, available_at, created_at)
		SELECT gen_random_uuid(), 'test:' || gen_random_uuid(), 'withdrawal.confirmed', 'withdrawal',
		       gen_random_uuid()::text, 1, '{}', clock_timestamp(), clock_timestamp(), clock_timestamp()
		  FROM generate_series(1, ?)`, n)
}

// The worker on the runtime role's own pool, as production runs it, counting the statements in flight at once.
func newLane(t *testing.T, owner *gorm.DB, m *merchant) (*webhooks.Worker, *atomic.Int64) {
	t.Helper()
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, owner, testutil.PostgresRuntimeRole)),
		&gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open a runtime pool: %v", err)
	}
	t.Cleanup(func() {
		if pool, err := runtime.DB(); err == nil {
			_ = pool.Close()
		}
	})
	var inFlight, peak atomic.Int64
	enter := func(*gorm.DB) {
		now := inFlight.Add(1)
		for seen := peak.Load(); now > seen && !peak.CompareAndSwap(seen, now); seen = peak.Load() {
		}
	}
	leave := func(*gorm.DB) { inFlight.Add(-1) }
	for _, err := range []error{
		runtime.Callback().Row().Before("gorm:row").Register("test:enter", enter),
		runtime.Callback().Row().After("gorm:row").Register("test:leave", leave),
		runtime.Callback().Raw().Before("gorm:raw").Register("test:enter", enter),
		runtime.Callback().Raw().After("gorm:raw").Register("test:leave", leave),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	store, err := webhooks.NewStore(runtime)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := webhooks.NewSigner(bytes.Repeat([]byte("s"), 32))
	if err != nil {
		t.Fatal(err)
	}
	worker, err := webhooks.NewWorker(store, signer, m.Client(), webhooks.WorkerConfig{
		Owner: "throughput-test", LeaseDuration: time.Minute, RequestTimeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	return worker, &peak
}

func scalar(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := db.Raw(query, args...).Scan(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

// A gated endpoint takes four requests and holds them; the other drains all it has meanwhile.
func TestASlowEndpointHoldsOnlyItsOwnDeliveries(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	m := newMerchant(t, 0, "/slow")
	registerEndpoints(t, db, m, "/slow", "/fast")
	emitEvents(t, db, 12)
	worker, _ := newLane(t, db, m)

	done := make(chan error, 1)
	go func() { done <- worker.ProcessNext(context.Background()) }()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		fast, _ := m.count("/fast")
		slow, held := m.count("/slow")
		if slow != 0 {
			t.Fatalf("the gated endpoint answered %d", slow)
		}
		if fast == 12 && held == webhooks.EndpointConcurrency {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the fast endpoint got %d of its 12 deliveries while the slow one held %d at once, want %d",
				fast, held, webhooks.EndpointConcurrency)
		}
	}
	m.open("/slow")
	if err := <-done; err != nil {
		t.Fatalf("the run: %v", err)
	}
	for _, path := range []string{"/slow", "/fast"} {
		if received, peak := m.count(path); received != 12 || peak > webhooks.EndpointConcurrency {
			t.Fatalf("%s answered %d of 12 with %d at once, want all with at most %d", path, received, peak,
				webhooks.EndpointConcurrency)
		}
	}
}

// Twelve endpoints answering at once share the lane's few database turns; one run delivers everything due.
func TestManyEndpointsShareTheLanesDatabaseTurns(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	m := newMerchant(t, 0)
	paths := make([]string, 12)
	for index := range paths {
		paths[index] = fmt.Sprintf("/m%d", index)
	}
	registerEndpoints(t, db, m, paths...)
	emitEvents(t, db, 9)
	worker, peak := newLane(t, db, m)

	if err := worker.ProcessNext(context.Background()); err != nil {
		t.Fatalf("the run: %v", err)
	}
	if delivered := scalar(t, db, `SELECT count(*) FROM webhook_deliveries WHERE status = 'delivered'`); delivered != 108 {
		t.Fatalf("one run delivered %d of 108", delivered)
	}
	if got := peak.Load(); got > webhooks.DatabaseConcurrency {
		t.Fatalf("the lane ran %d statements at once, past its %d turns", got, webhooks.DatabaseConcurrency)
	}
}

// A run its claim window or fan-out window cut asks to run again; the one that finds nothing more does not.
func TestARunItsWindowCutAsksToRunAgain(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	m := newMerchant(t, 100*time.Millisecond)
	registerEndpoints(t, db, m, "/a")
	worker, _ := newLane(t, db, m)
	run := func() bool {
		t.Helper()
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("the run: %v", err)
		}
		return worker.Behind()
	}

	emitEvents(t, db, 12)
	webhooks.SetWindows(t, time.Minute, 50*time.Millisecond)
	if !run() {
		t.Fatal("a run whose claim window closed on a full batch did not ask to run again")
	}
	if pending := scalar(t, db, `SELECT count(*) FROM webhook_deliveries WHERE status = 'pending'`); pending == 0 {
		t.Fatal("the window closed with nothing left: the test proves nothing")
	}
	webhooks.SetWindows(t, time.Minute, time.Minute)
	if run() {
		t.Fatal("a run that delivered everything due asked to run again")
	}
	m.delay.Store(0)

	emitEvents(t, db, 150)
	webhooks.SetWindows(t, 0, time.Minute)
	if !run() {
		t.Fatal("a run whose fan-out window closed on a full batch did not ask to run again")
	}
	webhooks.SetWindows(t, time.Minute, time.Minute)
	if run() {
		t.Fatal("a run that published and delivered everything asked to run again")
	}
	if received, _ := m.count("/a"); received != 162 {
		t.Fatalf("the merchant got %d of 162", received)
	}
}

// The runbook's counts follow the code.
func TestTheRunbookStatesTheLanesConcurrency(t *testing.T) {
	raw, err := os.ReadFile("../../../../docs/runbooks/lane-backlog-alerts.md")
	if err != nil {
		t.Fatal(err)
	}
	runbook, n := strings.Join(strings.Fields(string(raw)), " "), webhooks.EndpointConcurrency
	for _, claim := range []string{
		fmt.Sprintf("drains each endpoint on its own, %d deliveries at a time", n),
		fmt.Sprintf("%d answers at a time per replica is all it gets (%d a second at 50 ms an answer)", n, n*20),
		fmt.Sprintf("Another replica adds %d deliveries at a time per endpoint", n),
	} {
		if !strings.Contains(runbook, claim) {
			t.Errorf("docs/runbooks/lane-backlog-alerts.md no longer says %q", claim)
		}
	}
}

// Back to pending before the last attempt; dead-lettered on it, where replay reaches it.
func TestALeaseThatExpiredOnTheLastAttemptIsDeadLettered(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	m := newMerchant(t, 0)
	registerEndpoints(t, db, m, "/a")
	emitEvents(t, db, 2)
	testutil.MustExec(t, db, `UPDATE outbox_events SET published_at = clock_timestamp()`)
	testutil.MustExec(t, db, `
		INSERT INTO webhook_deliveries (id, outbox_event_id, webhook_endpoint_id, status, attempt_count, max_attempts,
		                                next_attempt_at, replay_generation, created_at, updated_at)
		SELECT gen_random_uuid(), event.id, endpoint.id, 'pending', 0, attempts, clock_timestamp(), 0,
		       clock_timestamp(), clock_timestamp()
		  FROM (SELECT id, row_number() OVER (ORDER BY id) AS attempts FROM outbox_events) AS event
		 CROSS JOIN webhook_endpoints AS endpoint`)
	testutil.MustExec(t, db, `
		UPDATE webhook_deliveries
		   SET status = 'delivering', attempt_count = 1, lease_fencing_token = lease_fencing_token + 1,
		       lease_owner = 'a-replica-that-stopped', lease_acquired_at = clock_timestamp() - interval '2 minutes',
		       lease_expires_at = clock_timestamp() - interval '1 minute', last_attempt_at = clock_timestamp(),
		       next_attempt_at = NULL, updated_at = clock_timestamp()`)
	worker, _ := newLane(t, db, m)

	if err := worker.ProcessNext(context.Background()); err != nil {
		t.Fatalf("the run: %v", err)
	}
	if scalar(t, db, `SELECT count(*) FROM webhook_deliveries WHERE max_attempts = 1 AND status = 'failed'
		AND last_error_code = 'delivery_lease_expired' AND terminal_at IS NOT NULL`) != 1 {
		t.Fatal("a delivery whose lease expired on its last attempt was not dead-lettered")
	}
	if received, _ := m.count("/a"); received != 1 || scalar(t, db, `SELECT count(*) FROM webhook_deliveries
		WHERE max_attempts = 2 AND status = 'delivered' AND attempt_count = 2`) != 1 {
		t.Fatalf("the merchant got %d, want only the delivery with an attempt left, sent again", received)
	}
}
