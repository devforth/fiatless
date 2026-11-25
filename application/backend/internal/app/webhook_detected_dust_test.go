package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"fiatless/internal/config"
	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// Dust payments announced and confirmed before the lane ran: one run ends every detection superseded, unsent, and still
// sends each confirmation once and the honest event behind them.
func TestAnHonestWebhookIsNotHeldBehindDetectedDust(t *testing.T) {
	const dust = 150
	db := testutil.NewPostgresDB(t)
	testutil.AllowWebhookAddresses(t, db, "127.0.0.0/8")
	var (
		mu      sync.Mutex
		arrived = map[string]int{}
	)
	merchant := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		arrived[request.Header.Get("X-Fiatless-Event-Type")]++
		mu.Unlock()
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(merchant.Close)
	testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url, created_by) VALUES (gen_random_uuid(), ?, 'test')`,
		merchant.URL+"/hook")
	// Each dust payment's detection, then its confirmation a second later; the honest event comes last.
	testutil.MustExec(t, db, `
		INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id, schema_version,
		                           payload, occurred_at, available_at, created_at)
		SELECT gen_random_uuid(), 'test:' || gen_random_uuid(), kind, 'chain_transaction', 'dust:' || n, 1,
		       '{"fixture": true}', clock_timestamp() + later, clock_timestamp(), clock_timestamp()
		  FROM generate_series(1, ?) AS n
		 CROSS JOIN (VALUES ('transaction.detected', interval '0'), ('transaction.confirmed', interval '1 second'))
		       AS event (kind, later)`, dust)
	testutil.MustExec(t, db, `
		INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id, schema_version,
		                           payload, occurred_at, available_at, created_at)
		VALUES (gen_random_uuid(), 'test:honest', 'withdrawal.confirmed', 'withdrawal', 'honest', 1, '{"fixture": true}',
		        clock_timestamp() + interval '2 seconds', clock_timestamp(), clock_timestamp())`)

	key := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32))
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		task, err := buildWebhookDeliveryTask(runtime,
			config.WebhookConfig{SigningKey: key}, "detected-dust-test")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), task.Timeout)
		defer cancel()
		if err := task.Do(ctx); err != nil {
			t.Fatalf("a delivery run: %v", err)
		}
		if task.Again() {
			t.Fatal("a run that ended everything asked to run again")
		}
	})
	mu.Lock()
	defer mu.Unlock()
	if arrived["withdrawal.confirmed"] != 1 || arrived["transaction.confirmed"] != dust || arrived["transaction.detected"] != 0 {
		t.Fatalf("one run sent %v, want the honest event once, each of the %d confirmations once and no detection",
			arrived, dust)
	}
	var superseded int64
	if err := db.Raw(`SELECT count(*) FROM webhook_deliveries WHERE status = 'superseded' AND attempt_count = 0`).
		Scan(&superseded).Error; err != nil || superseded != dust {
		t.Fatalf("%d detections ended superseded without an attempt (err %v), want %d", superseded, err, dust)
	}
}
