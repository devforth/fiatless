package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fiatless/internal/config"
	"fiatless/internal/testutil"
	"fiatless/internal/webhooks"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The request reached the merchant and its answer was lost: the worker is freed, the delivery retried, the link redialled.
func TestAMerchantThatStopsAnsweringMidDeliveryHoldsTheWorkerOnlyToItsTimeout(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	testutil.AllowWebhookAddresses(t, db, "127.0.0.0/8")
	var (
		proxy   *testutil.Blackhole
		silence atomic.Bool
		mu      sync.Mutex
		seen    = map[string]int{}
	)
	merchant := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		seen[request.Header.Get("X-Fiatless-Event-Id")]++
		mu.Unlock()
		if silence.CompareAndSwap(true, false) {
			proxy.Freeze()
		}
		writer.WriteHeader(http.StatusOK)
	}))
	merchant.EnableHTTP2 = true
	merchant.StartTLS()
	t.Cleanup(merchant.Close)
	proxy = testutil.NewBlackhole(t, merchant.Listener.Addr().String())
	testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url, created_by) VALUES (gen_random_uuid(), ?, 'test')`,
		"https://"+proxy.Addr+"/hook")
	emit := func() uuid.UUID {
		id := uuid.New()
		testutil.MustExec(t, db, `
			INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id, schema_version,
			                           payload, occurred_at, available_at, created_at)
			VALUES (?, ?, 'withdrawal.confirmed', 'withdrawal', ?, 1, '{"fixture": true}', now(), now(), now())`,
			id, "test:"+id.String(), id.String())
		return id
	}
	count := func(query string, args ...any) int64 {
		var n int64
		if err := db.Raw(query, args...).Scan(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}
	key := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32))
	var answered, lost uuid.UUID

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		task, err := buildWebhookDeliveryTask(runtime,
			config.WebhookConfig{SigningKey: key}, "dead-connection-test")
		if err != nil {
			t.Fatal(err)
		}
		process := func() {
			ctx, cancel := context.WithTimeout(context.Background(), task.Timeout)
			defer cancel()
			if err := task.Do(ctx); err != nil {
				t.Fatalf("a delivery pass: %v", err)
			}
		}
		answered = emit()
		process()

		silence.Store(true)
		lost = emit()
		frozen := time.Now()
		process()
		if held := time.Since(frozen); held > config.WebhookRequestTimeout+2*time.Second {
			t.Fatalf("a merchant that stopped answering held the worker %s, past its %s timeout",
				held.Round(time.Millisecond), config.WebhookRequestTimeout)
		}
		if count(`SELECT count(*) FROM webhook_deliveries WHERE outbox_event_id = ? AND status = 'pending'
		             AND attempt_count = 1 AND last_error_code = 'endpoint_unreachable'`, lost) != 1 {
			t.Fatal("the delivery whose answer was lost is not pending a retry")
		}

		for count(`SELECT count(*) FROM webhook_deliveries WHERE status = 'delivered'`) < 2 {
			if time.Since(frozen) > testutil.DeadConnectionBound {
				t.Fatalf("no delivery reached the merchant for %s after its connection went silent, over %d "+
					"connections", time.Since(frozen).Round(time.Second), proxy.Dials())
			}
			emit()
			process()
		}
		if proxy.Dials() != 2 {
			t.Fatalf("deliveries recovered over %d connections, want a second one", proxy.Dials())
		}

		testutil.MustExec(t, db, `UPDATE webhook_deliveries SET next_attempt_at = clock_timestamp() WHERE status = 'pending'`)
		for pass := 0; count(`SELECT count(*) FROM webhook_deliveries WHERE status <> 'delivered'`) > 0; pass++ {
			if pass == 20 {
				t.Fatal("deliveries are still undelivered after 20 passes over a healthy connection")
			}
			process()
		}
	})
	mu.Lock()
	defer mu.Unlock()
	if seen[answered.String()] != 1 || seen[lost.String()] != 2 {
		t.Fatalf("the merchant got the answered event %d times and the lost one %d, want 1 and 2",
			seen[answered.String()], seen[lost.String()])
	}
}

// The task dials through the operator's private-address setting: unset, a loopback endpoint is never reached.
func TestTheDeliveryTaskReachesAPrivateEndpointOnlyOnceAllowed(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	var reached atomic.Int64
	merchant := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(merchant.Close)
	testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url, created_by) VALUES (gen_random_uuid(), ?, 'test')`,
		merchant.URL+"/hook")
	emit := func() {
		event := uuid.New()
		testutil.MustExec(t, db, `
			INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id, schema_version,
			                           payload, occurred_at, available_at, created_at)
			VALUES (?, ?, 'withdrawal.confirmed', 'withdrawal', ?, 1, '{"fixture": true}', now(), now(), now())`,
			event, "test:"+event.String(), event.String())
	}
	emit()
	key := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32))
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		task, err := buildWebhookDeliveryTask(runtime, config.WebhookConfig{SigningKey: key}, "private-address-test")
		if err != nil {
			t.Fatal(err)
		}
		run := func() {
			t.Helper()
			ctx, cancel := context.WithTimeout(context.Background(), task.Timeout)
			defer cancel()
			if err := task.Do(ctx); err != nil {
				t.Fatalf("a delivery pass: %v", err)
			}
		}
		run()
		if reached.Load() != 0 {
			t.Fatal("with no setting, the task reached an endpoint on a loopback address")
		}
		testutil.AllowWebhookAddresses(t, db, "127.0.0.0/8")
		testutil.MustExec(t, db, `UPDATE webhook_deliveries SET next_attempt_at = clock_timestamp() WHERE status = 'pending'`)
		run()
		if reached.Load() != 1 {
			t.Fatalf("with loopback allowed, the task reached the endpoint %d times, want once", reached.Load())
		}
		// Blocked again: the connection that delivery left in the pool carries nothing more.
		testutil.MustExec(t, db, `UPDATE webhook_private_addresses SET block_private_addresses = true`)
		emit()
		run()
		if reached.Load() != 1 {
			t.Fatalf("blocked again, the task reached the endpoint %d times, want the one allowed delivery", reached.Load())
		}
	})
}

// R26-SCALE-CONN: the idle pool is per host, so twenty endpoints on one merchant host keep a connection for each
// delivery in flight to them instead of redialling, and the per-host cap does not throttle them to one endpoint's share.
func TestEndpointsOnOneHostKeepTheirConnections(t *testing.T) {
	const endpoints, events = 20, 30
	db := testutil.NewPostgresDB(t)
	testutil.AllowWebhookAddresses(t, db, "127.0.0.0/8")
	var dialled, inFlight, peak atomic.Int64
	merchant := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		now := inFlight.Add(1)
		for seen := peak.Load(); now > seen && !peak.CompareAndSwap(seen, now); seen = peak.Load() {
		}
		time.Sleep(20 * time.Millisecond)
		inFlight.Add(-1)
		writer.WriteHeader(http.StatusOK)
	}))
	merchant.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			dialled.Add(1)
		}
	}
	merchant.StartTLS()
	t.Cleanup(merchant.Close)
	for endpoint := range endpoints {
		testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url, created_by) VALUES (gen_random_uuid(), ?, 'test')`,
			fmt.Sprintf("%s/hook/%d", merchant.URL, endpoint))
	}
	testutil.MustExec(t, db, `
		INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id, schema_version,
		                           payload, occurred_at, available_at, created_at)
		SELECT gen_random_uuid(), 'test:' || gen_random_uuid(), 'transaction.confirmed', 'chain_transaction',
		       gen_random_uuid()::text, 1, '{"fixture": true}', clock_timestamp(), clock_timestamp(), clock_timestamp()
		  FROM generate_series(1, ?)`, events)
	key := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32))
	// A pool, not one role connection: twenty endpoints' statements run at once.
	task, err := buildWebhookDeliveryTask(db, config.WebhookConfig{SigningKey: key},
		"one-host-test")
	if err != nil {
		t.Fatal(err)
	}
	for again := true; again; again = task.Again() {
		ctx, cancel := context.WithTimeout(context.Background(), task.Timeout)
		err := task.Do(ctx)
		cancel()
		if err != nil {
			t.Fatalf("a delivery run: %v", err)
		}
	}
	var delivered int64
	if err := db.Raw(`SELECT count(*) FROM webhook_deliveries WHERE status = 'delivered'`).Scan(&delivered).Error; err != nil {
		t.Fatal(err)
	}
	t.Logf("%d deliveries to %d endpoints on one host over %d connections, at most %d in flight", delivered, endpoints,
		dialled.Load(), peak.Load())
	if delivered != endpoints*events || dialled.Load() > endpoints*webhooks.EndpointConcurrency {
		t.Fatalf("%d of %d deliveries over %d connections, want at most one per delivery in flight (%d)", delivered,
			endpoints*events, dialled.Load(), endpoints*webhooks.EndpointConcurrency)
	}
	if peak.Load() <= webhooks.EndpointConcurrency {
		t.Fatalf("the merchant saw at most %d deliveries in flight, want more than one endpoint's %d", peak.Load(),
			webhooks.EndpointConcurrency)
	}
}

// Round 25's reproduction: an honest event behind 30 dust events reached the merchant 31 s later, one delivery a
// second. One run now publishes and delivers past a whole fan-out batch of dust, the honest event included.
func TestAnHonestWebhookIsNotHeldBehindOutsiderDust(t *testing.T) {
	const dust = 150
	db := testutil.NewPostgresDB(t)
	testutil.AllowWebhookAddresses(t, db, "127.0.0.0/8")
	var (
		mu      sync.Mutex
		arrived = map[string]int{}
	)
	merchant := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		arrived[request.Header.Get("X-Fiatless-Event-Id")]++
		mu.Unlock()
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(merchant.Close)
	testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url, created_by) VALUES (gen_random_uuid(), ?, 'test')`,
		merchant.URL+"/hook")
	testutil.MustExec(t, db, `
		INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id, schema_version,
		                           payload, occurred_at, available_at, created_at)
		SELECT gen_random_uuid(), 'test:' || gen_random_uuid(), 'transaction.confirmed', 'chain_transaction',
		       gen_random_uuid()::text, 1, '{"fixture": true}', clock_timestamp(), clock_timestamp(), clock_timestamp()
		  FROM generate_series(1, ?)`, dust)
	honest := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id, schema_version,
		                           payload, occurred_at, available_at, created_at)
		VALUES (?, ?, 'withdrawal.confirmed', 'withdrawal', ?, 1, '{"fixture": true}', clock_timestamp(),
		        clock_timestamp(), clock_timestamp())`, honest, "test:"+honest.String(), honest.String())

	key := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32))
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		task, err := buildWebhookDeliveryTask(runtime,
			config.WebhookConfig{SigningKey: key}, "dust-test")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), task.Timeout)
		defer cancel()
		if err := task.Do(ctx); err != nil {
			t.Fatalf("a delivery run: %v", err)
		}
		if task.Again() {
			t.Fatal("a run that delivered everything asked to run again")
		}
	})
	mu.Lock()
	defer mu.Unlock()
	if arrived[honest.String()] != 1 || len(arrived) != dust+1 {
		t.Fatalf("one run sent the honest event %d times and reached %d of %d events", arrived[honest.String()],
			len(arrived), dust+1)
	}
}

// Round 29 R29-SECIN-04 (DES-195): every delivery held its endpoint's response header whole, up to 10 MiB.
func TestADeliveryRefusesAResponseHeaderPastItsCap(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	testutil.AllowWebhookAddresses(t, db, "127.0.0.0/8")
	// A host each: an HTTP/2 header past the cap drops its whole connection.
	for _, http2 := range []bool{false, true} {
		// HTTP/2 allows ten fields' overhead past the cap.
		for path, size := range map[string]int{"/small": webhooks.MaxResponseHeaderBytes / 2, "/large": 2 * webhooks.MaxResponseHeaderBytes} {
			merchant := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("X-Pad", strings.Repeat("a", size))
				writer.WriteHeader(http.StatusOK)
			}))
			merchant.EnableHTTP2 = http2
			merchant.StartTLS()
			t.Cleanup(merchant.Close)
			testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url, created_by) VALUES (gen_random_uuid(), ?, 'test')`,
				merchant.URL+path)
		}
	}
	event := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id, schema_version,
		                           payload, occurred_at, available_at, created_at)
		VALUES (?, ?, 'withdrawal.confirmed', 'withdrawal', ?, 1, '{"fixture": true}', now(), now(), now())`,
		event, "test:"+event.String(), event.String())
	key := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32))
	task, err := buildWebhookDeliveryTask(db, config.WebhookConfig{SigningKey: key},
		"header-cap-test")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), task.Timeout)
	defer cancel()
	if err := task.Do(ctx); err != nil {
		t.Fatalf("a delivery run: %v", err)
	}
	var outcomes []struct {
		URL    string  `gorm:"column:url"`
		Status string  `gorm:"column:status"`
		Error  *string `gorm:"column:last_error_code"`
	}
	if err := db.Raw(`SELECT endpoint.url, delivery.status, delivery.last_error_code
	                    FROM webhook_deliveries AS delivery
	                    JOIN webhook_endpoints AS endpoint ON endpoint.id = delivery.webhook_endpoint_id`).
		Scan(&outcomes).Error; err != nil {
		t.Fatal(err)
	}
	if len(outcomes) != 4 {
		t.Fatalf("%d deliveries, want one to each of 4 endpoints", len(outcomes))
	}
	for _, outcome := range outcomes {
		code := ""
		if outcome.Error != nil {
			code = *outcome.Error
		}
		refused := outcome.Status == "pending" && code == "endpoint_unreachable"
		if strings.HasSuffix(outcome.URL, "/large") != refused || (!refused && outcome.Status != "delivered") {
			t.Errorf("%s: %s %q, want a header past the cap refused and one below it delivered",
				outcome.URL, outcome.Status, code)
		}
	}
}
