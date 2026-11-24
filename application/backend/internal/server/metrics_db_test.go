package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/app"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/config"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes/publicapi"
	"fiatless/internal/tasks"
	"fiatless/internal/testutil"
	"fiatless/internal/webhooks"
)

func TestMetricsCollectorRunsAgainstRealSchema(t *testing.T) {
	// The container starts per test, not in TestMain: each cleanup tears down the shared handle.
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	collector := newMetricsCollector(testutil.NewPostgresDB(t), nil, nil)

	rendered, err := collector.render(context.Background())
	if err != nil {
		t.Fatalf("render metrics: %v", err)
	}
	if !strings.Contains(rendered, "fiatless_up 1\n") {
		t.Fatalf("missing liveness series:\n%s", rendered)
	}
	for _, want := range []string{
		"# TYPE fiatless_outbox_events_unpublished gauge",
		"fiatless_outbox_events_unpublished 0",
		"# TYPE fiatless_outbox_oldest_unpublished_seconds gauge",
		"fiatless_outbox_oldest_unpublished_seconds 0",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered output missing %q:\n%s", want, rendered)
		}
	}

	if err := collector.db.Exec(`
		INSERT INTO webhook_endpoints (id, url, created_by)
		VALUES (gen_random_uuid(), 'https://merchant.example.com/hook', 'metrics-test')
	`).Error; err != nil {
		t.Fatalf("seed endpoint: %v", err)
	}
	if err := collector.db.Exec(`
		INSERT INTO outbox_events (
			id, deduplication_key, event_type, aggregate_type,
			aggregate_id, schema_version, payload, occurred_at, available_at
		) VALUES (
			gen_random_uuid(), 'metrics-test', 'deposit.confirmed', 'wallet',
			'w1', 1, '{}'::jsonb, now(), now()
		)
	`).Error; err != nil {
		t.Fatalf("seed event: %v", err)
	}

	collector.expires = collector.now()
	rendered, err = collector.render(context.Background())
	if err != nil {
		t.Fatalf("re-render metrics: %v", err)
	}
	if !strings.Contains(rendered, "fiatless_outbox_events_unpublished 1") {
		t.Fatalf("backlog gauge did not move:\n%s", rendered)
	}
	if strings.Contains(rendered, "fiatless_outbox_oldest_unpublished_seconds 0\n") {
		t.Fatalf("oldest-unpublished age stayed at zero with a backlog:\n%s", rendered)
	}
}

// Only what an active endpoint can be sent now ages: not a delivery in backoff, one out of attempts, or one to a
// disabled endpoint.
func TestTheWebhookDeliveryAgeCountsOnlyWhatIsDue(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	db := testutil.NewPostgresDB(t)
	collector := newMetricsCollector(db, nil, nil)
	active, disabled := uuid.New(), uuid.New()
	mustSeed(t, db, `INSERT INTO webhook_endpoints (id, url, created_by)
		VALUES (?, 'https://merchant.example.com/a', 'metrics-test'), (?, 'https://merchant.example.com/b', 'metrics-test')`,
		active, disabled)
	due := func(endpoint uuid.UUID, after string) uuid.UUID {
		event, delivery := uuid.New(), uuid.New()
		mustSeed(t, db, `
			INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id, schema_version,
			                           payload, occurred_at, available_at, published_at)
			VALUES (?, ?, 'withdrawal.confirmed', 'withdrawal', ?, 1, '{"fixture": true}', now(), now(), now())`,
			event, "test:"+event.String(), event.String())
		mustSeed(t, db, `
			INSERT INTO webhook_deliveries (id, outbox_event_id, webhook_endpoint_id, status, attempt_count,
			                                next_attempt_at, replay_generation, created_at, updated_at)
			VALUES (?, ?, ?, 'pending', 0, clock_timestamp() + ?::interval, 0, clock_timestamp() - interval '2 hours',
			        clock_timestamp())`, delivery, event, endpoint, after)
		return delivery
	}
	age := func() float64 {
		t.Helper()
		collector.expires = collector.now()
		rendered, err := collector.render(context.Background())
		if err != nil {
			t.Fatalf("render metrics: %v", err)
		}
		for line := range strings.SplitSeq(rendered, "\n") {
			if value, ok := strings.CutPrefix(line, "fiatless_webhook_oldest_due_delivery_seconds "); ok {
				var seconds float64
				if _, err := fmt.Sscan(value, &seconds); err != nil {
					t.Fatalf("parse %q: %v", line, err)
				}
				return seconds
			}
		}
		t.Fatalf("no fiatless_webhook_oldest_due_delivery_seconds sample:\n%s", rendered)
		return 0
	}

	due(active, "10 minutes")
	if got := age(); got != 0 {
		t.Fatalf("a delivery in backoff aged %.1f s, want 0", got)
	}
	exhausted := due(active, "-30 minutes")
	mustSeed(t, db, `UPDATE webhook_deliveries SET attempt_count = max_attempts WHERE id = ?`, exhausted)
	due(disabled, "-1 hour")
	mustSeed(t, db, `UPDATE webhook_endpoints SET status = 'disabled', disabled_reason_code = 'metrics_test',
		updated_at = clock_timestamp() WHERE id = ?`, disabled)
	due(active, "-2 minutes")
	if got := age(); got < 115 || got > 300 {
		t.Fatalf("the oldest due delivery aged %.1f s, want about 120: only the one due 2 minutes ago counts", got)
	}
}

// Behind 100,000 dust deliveries to one endpoint and as many unpublished events, on absent, stale and fresh
// statistics: a fan-out batch, the other endpoint's claim and the delivery age each read a handful of rows.
func TestTheDeliveryLaneReadsAHandfulOfRowsBehindDust(t *testing.T) {
	const dust = 100_000
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()
	for _, statistics := range []string{"absent", "stale", "fresh"} {
		t.Run(statistics, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			for _, table := range []string{"outbox_events", "webhook_deliveries", "webhook_endpoints"} {
				mustSeed(t, db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
			}
			flood, honest := uuid.New(), uuid.New()
			mustSeed(t, db, `INSERT INTO webhook_endpoints (id, url, created_by)
				VALUES (?, 'https://merchant.example.com/flood', 'scale-test'), (?, 'https://merchant.example.com/b', 'scale-test')`,
				flood, honest)
			// Even events are fanned out and due to the flooded endpoint; odd ones wait unpublished.
			seed := func(from, to int) {
				mustSeed(t, db, `
					INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id,
					                           schema_version, payload, occurred_at, available_at, created_at, published_at)
					SELECT gen_random_uuid(), 'test:' || n, 'transaction.confirmed', 'chain_transaction', 'dust:' || n, 1,
					       '{}', clock_timestamp(), clock_timestamp(), clock_timestamp(),
					       CASE WHEN n % 2 = 0 THEN clock_timestamp() END
					  FROM generate_series(?::int, ?::int) AS n`, from, to)
				mustSeed(t, db, `
					INSERT INTO webhook_deliveries (id, outbox_event_id, webhook_endpoint_id, status, attempt_count,
					                                next_attempt_at, replay_generation, created_at, updated_at)
					SELECT gen_random_uuid(), event.id, ?, 'pending', 0, clock_timestamp(), 0, clock_timestamp(),
					       clock_timestamp()
					  FROM outbox_events AS event
					 WHERE event.published_at IS NOT NULL
					   AND NOT EXISTS (SELECT 1 FROM webhook_deliveries AS d WHERE d.outbox_event_id = event.id)`, flood)
			}
			seed(1, 2000)
			if statistics == "stale" {
				mustSeed(t, db, `ANALYZE`)
			}
			seed(2001, 2*dust)
			mustSeed(t, db, `
				INSERT INTO webhook_deliveries (id, outbox_event_id, webhook_endpoint_id, status, attempt_count,
				                                next_attempt_at, replay_generation, created_at, updated_at)
				SELECT gen_random_uuid(), id, ?, 'pending', 0, clock_timestamp(), 0, clock_timestamp(), clock_timestamp()
				  FROM outbox_events WHERE published_at IS NOT NULL ORDER BY created_at DESC LIMIT 1`, honest)
			if statistics == "fresh" {
				mustSeed(t, db, `ANALYZE`)
			}

			// Rows and index entries of table one step read, as the api's role runs it, rolled back.
			reads := func(table, plans string, step func(tx *gorm.DB) error) int64 {
				t.Helper()
				var read int64
				testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
					tx := runtime.Begin()
					defer tx.Rollback()
					mustSeed(t, tx, `SET LOCAL plan_cache_mode = `+plans)
					count := func() (n int64) {
						if err := tx.Raw(`
							SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0) + (
							       SELECT COALESCE(sum(pg_stat_get_xact_tuples_returned(indexrelid)), 0)
							         FROM pg_index WHERE indrelid = ?::regclass)
							  FROM pg_stat_xact_user_tables WHERE relname = ?`, table, table).Scan(&n).Error; err != nil {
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
				t.Logf("%s plans: %d rows and entries of %s read", plans, read, table)
				return read
			}
			ctx := context.Background()
			for _, plans := range []string{"auto", "force_generic_plan"} {
				if read := reads("outbox_events", plans, func(tx *gorm.DB) error {
					store, err := webhooks.NewStore(tx)
					if err != nil {
						return err
					}
					if published, err := store.FanOut(ctx, 100); err != nil || published != 100 {
						return fmt.Errorf("fanned out %d: %w", published, err)
					}
					return nil
				}); read > dust/10 {
					t.Errorf("%s plans: one fan-out of 100 read %d behind %d unpublished", plans, read, dust)
				}
				if read := reads("webhook_deliveries", plans, func(tx *gorm.DB) error {
					store, err := webhooks.NewStore(tx)
					if err != nil {
						return err
					}
					if claims, err := store.ClaimDue(ctx, "scale-test", time.Minute, honest, 4); err != nil || len(claims) != 1 {
						return fmt.Errorf("claimed %d: %w", len(claims), err)
					}
					return nil
				}); read > dust/100 {
					t.Errorf("%s plans: the other endpoint's claim read %d behind %d due to the flooded one", plans, read,
						dust)
				}
				if read := reads("webhook_deliveries", plans, func(tx *gorm.DB) error {
					var age float64
					return tx.Raw(webhookDueAgeSQL).Scan(&age).Error
				}); read > dust/100 {
					t.Errorf("%s plans: the delivery age read %d behind %d due", plans, read, dust)
				}
			}
		})
	}
}

const (
	metricsLaneTaskName  = "MetricsMoneyLane"
	optionalLaneTaskName = "MetricsOptionalLane"
	removedTaskName      = "MetricsDroppedNetworkLane"
)

// Scrapes as fiatless_runtime, the deployed role, so a missing GRANT fails here.
func TestMetricsExportTheLaneSignals(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	ownerDB := testutil.NewPostgresDB(t)
	seedHaltedCheckpoint(t, ownerDB)
	// A task no process schedules any more, as a network dropped from the configuration leaves: its row stays
	// behind, and nothing will write it again.
	mustSeed(t, ownerDB, `
		INSERT INTO task_health (task_name, state, cycle_delay_seconds, timeout_seconds, runner_id,
		                         last_started_at, last_success_at, run_count, success_count, created_at, updated_at)
		VALUES (?, 'succeeded', 60, 60, 'earlier-process', now() - interval '2 hours', now() - interval '2 hours',
		        1, 1, now() - interval '2 hours', now() - interval '2 hours')`, removedTaskName)
	runtimeDB := openRuntimeDatabase(t, ownerDB)
	scheduler := seedLaneHeartbeat(t, runtimeDB, metricsLaneTaskName)
	// Optional lanes skip /readyz but not the alerts: the treasury custody readers are optional.
	cycle := time.Minute
	if err := tasks.Schedule(scheduler, runtimeDB, tasks.Task{
		Name: optionalLaneTaskName, Timeout: 10 * time.Second, CycleDelay: &cycle, Optional: true,
		Do: func(context.Context) error { return nil },
	}); err != nil {
		t.Fatalf("schedule the optional lane: %v", err)
	}
	waitForTaskState(t, runtimeDB, optionalLaneTaskName, "succeeded")

	// Through the router, so the process's own scheduler is what the scrape reads.
	digest := sha256.Sum256([]byte("metrics-secret"))
	router := newRouter(&app.App{
		Config: &config.Config{Mode: config.ModeMainnet, APIAuth: config.APIAuthConfig{KeysJSON: fmt.Sprintf(
			`[{"id":"metrics","sha256":%q,"scopes":["admin:metrics"]}]`, hex.EncodeToString(digest[:]))}},
		Repositories: repositories.NewRepositories(runtimeDB),
		Scheduler:    scheduler,
	}, publicapi.NewHandler(nil, config.WebhookConfig{}))
	request := httptest.NewRequest(http.MethodGet, "/api/v1/metrics", nil)
	request.Header.Set("Authorization", "Bearer metrics-secret")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	rendered := response.Body.String()
	if response.Code != http.StatusOK {
		t.Fatalf("scrape as the runtime role = %d: %s", response.Code, rendered)
	}
	if strings.Contains(rendered, `task="`+removedTaskName+`"`) {
		t.Fatalf("a task no process schedules is exported, so it pages LaneHeartbeatMissing:\n%s", rendered)
	}
	if !strings.Contains(rendered, `fiatless_task_consecutive_failures{task="`+optionalLaneTaskName+`"} 0`) {
		t.Fatalf("an optional lane is not exported, so its failures never page:\n%s", rendered)
	}

	for _, want := range []string{
		"fiatless_chain_sync_checkpoints_halted 1",
		`fiatless_chain_sync_checkpoint_age_seconds{network_id=`,
		`fiatless_chain_sync_checkpoint_position{network_id=`,
		`fiatless_task_heartbeat_age_seconds{task="` + metricsLaneTaskName + `"}`,
		`fiatless_task_consecutive_failures{task="` + metricsLaneTaskName + `"} 0`,
		`fiatless_task_running_seconds{task="` + metricsLaneTaskName + `"} 0`,
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered output missing %q:\n%s", want, rendered)
		}
	}

	// ReplicaNotReady alerts on this series; without the process's readiness probe it is never exported.
	metricLine(t, rendered, "fiatless_ready ")

	// Never-succeeded reports -1, so it cannot share a value with just-succeeded.
	success := metricLine(t, rendered, `fiatless_task_last_success_age_seconds{task="`+metricsLaneTaskName+`"}`)
	if strings.HasSuffix(success, " -1") {
		t.Fatalf("a lane that succeeded reports the never-succeeded sentinel: %q", success)
	}

	// The process's collector compares the kept totals beside its scrapes: a scrape past the cache shows the pass.
	for deadline := time.Now().Add(30 * time.Second); ; {
		time.Sleep(500 * time.Millisecond)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if age, ok := gaugeValue(response.Body.String(), "fiatless_kept_totals_checked_seconds"); ok && age >= 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no kept totals pass finished beside the scrapes:\n%s", response.Body.String())
		}
	}
}

func metricLine(t *testing.T, rendered, prefix string) string {
	t.Helper()
	for _, line := range strings.Split(rendered, "\n") {
		if strings.HasPrefix(line, prefix) {
			return line
		}
	}
	t.Fatalf("no series starting %q:\n%s", prefix, rendered)
	return ""
}

func seedLaneHeartbeat(t *testing.T, runtimeDB *gorm.DB, name string) gocron.Scheduler {
	t.Helper()

	scheduler, err := gocron.NewScheduler()
	if err != nil {
		t.Fatalf("create scheduler: %v", err)
	}
	t.Cleanup(func() { _ = scheduler.Shutdown() })

	cycle := time.Minute
	if err := tasks.Schedule(scheduler, runtimeDB, tasks.Task{
		Name:       name,
		Timeout:    10 * time.Second,
		CycleDelay: &cycle,
		Do:         func(context.Context) error { return nil },
	}); err != nil {
		t.Fatalf("schedule metrics lane: %v", err)
	}
	scheduler.Start()
	waitForTaskState(t, runtimeDB, name, "succeeded")
	return scheduler
}

func seedHaltedCheckpoint(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()

	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	mustSeed(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Tronix', 'TRX', true)`, coinID, "trx-"+suffix)
	mustSeed(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chainID, "tron-"+suffix, coinID)
	mustSeed(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'metrics scrape test', 'TRX', ?)`,
		blockchainID, chainID, string(models.TronTestnetNile))

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: "0x2b6653dc",
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "metrics scrape test", VerificationSource: "test",
	}}, "metrics-scrape-test"); err != nil {
		t.Fatalf("provision canonical configuration: %v", err)
	}

	blockHash := "0x" + strings.Repeat("ab", 32)
	blockID := uuid.New()
	mustSeed(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 1, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, blockchainID, blockHash, "0x"+strings.Repeat("cd", 32))
	mustSeed(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, allowlist_revision, version, next_position,
			last_block_id, last_block_hash, observed_position, observed_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag, halted_at, halt_reason, last_error, created_at, updated_at
		) VALUES (?, ?, 'live:tron:canonical:v1', 1, 1, 2, ?, ?, 1, ?, now(), now(),
			true, 0, clock_timestamp(), 'reorg deeper than policy',
			'reorg depth 12 exceeds 6 confirmations', now(), now())`,
		uuid.New(), blockchainID, blockID, blockHash, blockHash)
	return blockchainID
}

func mustSeed(t *testing.T, db *gorm.DB, query string, args ...any) {
	t.Helper()
	if err := db.Exec(query, args...).Error; err != nil {
		t.Fatalf("seed failed: %v", err)
	}
}
