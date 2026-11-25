package server

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// Behind 100,000 deliveries that ended long ago, on absent, stale and fresh statistics: the per-status count reads
// the live deliveries alone, and the failed ones come from their running total.
func TestTheDeliveryCountReadsOnlyWhatIsLive(t *testing.T) {
	testutil.Budget(t)
	requireDeliveryCountOfLive(t, 100_000, "absent", "stale", "fresh")
}

// The per-commit copy: each live status's value behind 20 ended deliveries.
func TestTheDeliveryCountNamesEachLiveStatus(t *testing.T) {
	requireDeliveryCountOfLive(t, 20, "absent")
}

func requireDeliveryCountOfLive(t *testing.T, ended int, statistics ...string) {
	t.Helper()
	for _, statistics := range statistics {
		t.Run(statistics, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			for _, table := range []string{"outbox_events", "webhook_deliveries"} {
				mustSeed(t, db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
			}
			mustSeed(t, db, `INSERT INTO webhook_endpoints (id, url, created_by)
				VALUES (gen_random_uuid(), 'https://merchant.example.com/a', 'scale-test')`)
			mustSeed(t, db, `
				INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id,
				                           schema_version, payload, occurred_at, available_at, created_at, published_at)
				SELECT gen_random_uuid(), 'test:' || n, 'transaction.confirmed', 'chain_transaction', n::text, 1, '{}',
				       now(), now(), now(), now()
				  FROM generate_series(1, ?) AS n`, ended+18)
			mustSeed(t, db, `
				INSERT INTO webhook_deliveries (id, outbox_event_id, webhook_endpoint_id, status, attempt_count,
				                                next_attempt_at, replay_generation, created_at, updated_at)
				SELECT gen_random_uuid(), event.id, endpoint.id, 'pending', 0, clock_timestamp(), 0, clock_timestamp(),
				       clock_timestamp()
				  FROM outbox_events AS event CROSS JOIN webhook_endpoints AS endpoint`)
			if statistics == "stale" {
				mustSeed(t, db, `ANALYZE`)
			}
			// Claimed, then all but eight delivered and three of those failed; the history is vacuumed long since.
			events := "outbox_event_id IN (SELECT id FROM outbox_events WHERE aggregate_id::int <= " +
				strconv.Itoa(ended+8) + ")"
			mustSeed(t, db, `
				UPDATE webhook_deliveries
				   SET status = 'delivering', attempt_count = 1, lease_fencing_token = 1, lease_owner = 'scale-test',
				       lease_acquired_at = clock_timestamp(), lease_expires_at = clock_timestamp() + interval '1 minute',
				       last_attempt_at = clock_timestamp(), next_attempt_at = NULL, updated_at = clock_timestamp()
				 WHERE `+events)
			mustSeed(t, db, `
				UPDATE webhook_deliveries
				   SET status = 'delivered', last_status_code = 200, delivered_at = clock_timestamp(),
				       terminal_at = clock_timestamp(), lease_owner = NULL, lease_acquired_at = NULL,
				       lease_expires_at = NULL, updated_at = clock_timestamp()
				 WHERE status = 'delivering' AND outbox_event_id IN (
				       SELECT id FROM outbox_events WHERE aggregate_id::int <= ?)`, ended)
			mustSeed(t, db, `
				UPDATE webhook_deliveries
				   SET status = 'failed', last_status_code = 500, last_error_code = 'endpoint_rejected',
				       terminal_at = clock_timestamp(), lease_owner = NULL, lease_acquired_at = NULL,
				       lease_expires_at = NULL, updated_at = clock_timestamp()
				 WHERE status = 'delivering' AND outbox_event_id IN (
				       SELECT id FROM outbox_events WHERE aggregate_id::int <= ?)`, ended+3)
			mustSeed(t, db, `VACUUM webhook_deliveries`)
			if statistics == "fresh" {
				mustSeed(t, db, `ANALYZE`)
			}

			for _, plans := range []string{"auto", "force_generic_plan"} {
				testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
					tx := runtime.Begin()
					defer tx.Rollback()
					mustSeed(t, tx, `SET LOCAL plan_cache_mode = `+plans)
					read := func() (n int64) {
						if err := tx.Raw(`
							SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0) + (
							       SELECT COALESCE(sum(pg_stat_get_xact_tuples_returned(indexrelid)), 0)
							         FROM pg_index WHERE indrelid = 'webhook_deliveries'::regclass)
							  FROM pg_stat_xact_user_tables WHERE relname = 'webhook_deliveries'`).Scan(&n).Error; err != nil {
							t.Fatal(err)
						}
						return n
					}
					before := read()
					samples, err := newMetricsCollector(tx, nil, nil).collectStateCounts(context.Background(),
						webhookDeliveriesQuery(t))
					if err != nil {
						t.Fatalf("%s plans: count: %v", plans, err)
					}
					reads := read() - before
					counted := map[string]float64{}
					for _, sample := range samples {
						counted[sample.labels["status"]] = sample.value
					}
					t.Logf("%s plans: %v, reading %d rows and entries", plans, counted, reads)
					if want := map[string]float64{"pending": 10, "delivering": 5, "failed": 3}; !reflect.DeepEqual(
						counted, want) {
						t.Errorf("%s plans: counted %v, want %v", plans, counted, want)
					}
					if reads > 1000 {
						t.Errorf("%s plans: the count read %d rows and entries behind %d ended deliveries", plans,
							reads, ended)
					}
				})
			}
		})
	}
}

func webhookDeliveriesQuery(t *testing.T) stateCountQuery {
	t.Helper()
	for _, query := range metricsStateQueries {
		if query.metric == "fiatless_webhook_deliveries" {
			if !strings.Contains(query.help, "removing old deliveries never lowers them. Delivered ones are not counted") {
				t.Fatalf("the help no longer says the ended counts are running totals: %q", query.help)
			}
			return query
		}
	}
	t.Fatal("no fiatless_webhook_deliveries state query")
	return stateCountQuery{}
}
