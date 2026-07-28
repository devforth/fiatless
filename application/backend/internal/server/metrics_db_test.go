package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/models"
	"fiatless/internal/tasks"
	"fiatless/internal/testutil"
)

// TestMetricsCollectorRunsAgainstRealSchema is the check that matters: every
// query names real tables and columns the runtime role can read. A typo here
// would otherwise only surface as a permanently failing scrape in production.
func TestMetricsCollectorRunsAgainstRealSchema(t *testing.T) {
	// This package starts the container per database-backed test rather than in
	// a TestMain, because the shared handle is torn down by each cleanup.
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	collector := newMetricsCollector(testutil.NewPostgresDB(t))

	rendered, err := collector.render(context.Background())
	if err != nil {
		t.Fatalf("render metrics: %v", err)
	}
	if !strings.Contains(rendered, "fiatless_up 1\n") {
		t.Fatalf("missing liveness series:\n%s", rendered)
	}
	// Backlog gauges must be present on an idle system too — an absent series
	// and a zero series mean opposite things to an alert.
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

	// Every grouped query must execute; an empty table simply contributes no
	// series, but a broken query fails the render above.
	if err := collector.db.Exec(`
		INSERT INTO webhook_endpoints (id, project_id, url, created_by)
		VALUES (gen_random_uuid(), ?, 'https://merchant.example.com/hook', 'metrics-test')
	`, defaultMetricsProjectID).Error; err != nil {
		t.Fatalf("seed endpoint: %v", err)
	}
	if err := collector.db.Exec(`
		INSERT INTO outbox_events (
			id, project_id, deduplication_key, event_type, aggregate_type,
			aggregate_id, schema_version, payload, occurred_at, available_at
		) VALUES (
			gen_random_uuid(), ?, 'metrics-test', 'deposit.confirmed', 'wallet',
			'w1', 1, '{}'::jsonb, now(), now()
		)
	`, defaultMetricsProjectID).Error; err != nil {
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

const defaultMetricsProjectID = "00000000-0000-0000-0000-000000000001"

// metricsLaneTaskName is the lane whose heartbeat the scrape must carry.
const metricsLaneTaskName = "MetricsMoneyLane"

// TestMetricsExportTheLaneSignals covers the two collectors that produce no
// series at all on an empty database — the scanner checkpoints and the task
// heartbeats. "The query executed" is not evidence for a gauge: a gauge that
// always reads zero and a gauge that is working look identical until something
// is actually wrong.
//
// It scrapes as fiatless_runtime, which is the role the deployed process holds.
// A missing GRANT would otherwise only surface as a permanently failing scrape
// in production.
func TestMetricsExportTheLaneSignals(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	ownerDB := testutil.NewPostgresDB(t)
	seedHaltedCheckpoint(t, ownerDB)
	runtimeDB := openRuntimeDatabase(t, ownerDB)
	seedLaneHeartbeat(t, runtimeDB, metricsLaneTaskName)

	rendered, err := newMetricsCollector(runtimeDB).render(context.Background())
	if err != nil {
		t.Fatalf("render metrics as the runtime role: %v", err)
	}

	for _, want := range []string{
		// A halted scanner and a slow one produce the same climbing age; only
		// this series says which, and it has a runbook.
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

	// "Just succeeded" and "never succeeded" must not share a value, so the
	// never case reports -1 and a lane that has run must not.
	success := metricLine(t, rendered, `fiatless_task_last_success_age_seconds{task="`+metricsLaneTaskName+`"}`)
	if strings.HasSuffix(success, " -1") {
		t.Fatalf("a lane that succeeded reports the never-succeeded sentinel: %q", success)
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

// seedLaneHeartbeat runs one recurring lane to a first success through the real
// scheduler, so the heartbeat series come from the runner rather than from an
// INSERT the test wrote.
func seedLaneHeartbeat(t *testing.T, runtimeDB *gorm.DB, name string) {
	t.Helper()

	tasks.UseHeartbeats(runtimeDB)
	t.Cleanup(func() { tasks.UseHeartbeats(nil) })

	scheduler, err := gocron.NewScheduler()
	if err != nil {
		t.Fatalf("create scheduler: %v", err)
	}
	t.Cleanup(func() { _ = scheduler.Shutdown() })

	cycle := time.Minute
	if err := tasks.Schedule(scheduler, tasks.Task{
		Name:       name,
		Timeout:    10 * time.Second,
		CycleDelay: &cycle,
		Do:         func(context.Context) error { return nil },
	}); err != nil {
		t.Fatalf("schedule metrics lane: %v", err)
	}
	scheduler.Start()
	waitForTaskState(t, runtimeDB, name, "succeeded")
}

// seedHaltedCheckpoint builds one network through the real provisioning path
// and parks its scanner. The provisioning call is what writes the asset
// allowlist revision the checkpoint's foreign key requires.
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
