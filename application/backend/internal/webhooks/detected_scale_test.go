package webhooks_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
	"fiatless/internal/webhooks"
)

// Behind 100,000 dust payments, each detected and confirmed and due to another endpoint: a claim's detection checks
// and the lane's lease recovery read a handful of rows, on absent, stale and fresh statistics, auto and generic plans.
func TestTheDetectionChecksReadAHandfulOfRowsBehindDust(t *testing.T) {
	testutil.Budget(t)
	const dust = 100_000
	for _, statistics := range []string{"absent", "stale", "fresh"} {
		t.Run(statistics, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			for _, table := range []string{"outbox_events", "webhook_deliveries", "webhook_endpoints"} {
				testutil.MustExec(t, db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
			}
			flood, honest := uuid.New(), uuid.New()
			testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url, created_by)
				VALUES (?, 'https://merchant.example.com/flood', 'scale-test'), (?, 'https://merchant.example.com/b', 'scale-test')`,
				flood, honest)
			// Each dust payment's detection, then its confirmation, both fanned out and due to the flooded endpoint.
			seed := func(from, to int) {
				testutil.MustExec(t, db, `
					INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id,
					                           schema_version, payload, occurred_at, available_at, created_at, published_at)
					SELECT gen_random_uuid(), 'test:' || kind || ':' || n, kind, 'chain_transaction', 'dust:' || n, 1, '{}',
					       stamp, stamp, stamp, stamp
					  FROM generate_series(?::int, ?::int) AS n
					 CROSS JOIN LATERAL (VALUES ('transaction.detected', clock_timestamp()),
					                            ('transaction.confirmed', clock_timestamp() + interval '1 second'))
					       AS event (kind, stamp)`, from, to)
				testutil.MustExec(t, db, `
					INSERT INTO webhook_deliveries (id, outbox_event_id, webhook_endpoint_id, status, attempt_count,
					                                next_attempt_at, replay_generation, created_at, updated_at)
					SELECT gen_random_uuid(), event.id, ?, 'pending', 0, clock_timestamp(), 0, clock_timestamp(),
					       clock_timestamp()
					  FROM outbox_events AS event
					 WHERE NOT EXISTS (SELECT 1 FROM webhook_deliveries AS d WHERE d.outbox_event_id = event.id)`, flood)
			}
			seed(1, 1000)
			if statistics == "stale" {
				testutil.MustExec(t, db, `ANALYZE`)
			}
			seed(1001, dust/2)
			// The honest endpoint's due work: a payment's detection and confirmation, and a confirmation alone.
			testutil.MustExec(t, db, `
				INSERT INTO webhook_deliveries (id, outbox_event_id, webhook_endpoint_id, status, attempt_count,
				                                next_attempt_at, replay_generation, created_at, updated_at)
				SELECT gen_random_uuid(), id, ?, 'pending', 0, clock_timestamp(), 0, clock_timestamp(), clock_timestamp()
				  FROM outbox_events WHERE aggregate_id IN ('dust:7', 'dust:9') AND NOT (aggregate_id = 'dust:9' AND
				       event_type = 'transaction.detected')`, honest)
			if statistics == "fresh" {
				testutil.MustExec(t, db, `ANALYZE`)
			}

			reads := func(plans string, step func(tx *gorm.DB) error) int64 {
				t.Helper()
				var read int64
				testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
					tx := runtime.Begin()
					defer tx.Rollback()
					testutil.MustExec(t, tx, `SET LOCAL plan_cache_mode = `+plans)
					count := func() (n int64) {
						if err := tx.Raw(`
							SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0) + (
							       SELECT COALESCE(sum(pg_stat_get_xact_tuples_returned(indexrelid)), 0)
							         FROM pg_index WHERE indrelid IN ('outbox_events'::regclass, 'webhook_deliveries'::regclass))
							  FROM pg_stat_xact_user_tables WHERE relname IN ('outbox_events', 'webhook_deliveries')`).
							Scan(&n).Error; err != nil {
							t.Fatal(err)
						}
						return n
					}
					before := count()
					if err := step(tx); err != nil {
						t.Fatal(err)
					}
					read = count() - before
				})
				return read
			}
			ctx := context.Background()
			for _, plans := range []string{"auto", "force_generic_plan"} {
				if read := reads(plans, func(tx *gorm.DB) error {
					store, err := webhooks.NewStore(tx)
					if err != nil {
						return err
					}
					claims, err := store.ClaimDue(ctx, "scale-test", time.Minute, honest, 4)
					if err != nil {
						return err
					}
					superseded := 0
					for _, claim := range claims {
						if claim.Superseded {
							superseded++
						}
					}
					if len(claims) != 3 || superseded != 1 {
						return fmt.Errorf("claimed %d with %d superseded, want 3 with the detection superseded", len(claims), superseded)
					}
					return nil
				}); read > dust/100 {
					t.Errorf("%s plans: a claim's detection checks read %d behind %d dust events", plans, read, dust)
				} else {
					t.Logf("%s plans: the claim read %d rows and entries", plans, read)
				}
				if read := reads(plans, func(tx *gorm.DB) error {
					store, err := webhooks.NewStore(tx)
					if err != nil {
						return err
					}
					return store.RecoverExpired(ctx)
				}); read > dust/100 {
					t.Errorf("%s plans: lease recovery read %d behind %d pending deliveries", plans, read, dust)
				} else {
					t.Logf("%s plans: lease recovery read %d rows and entries", plans, read)
				}
			}
		})
	}
}
