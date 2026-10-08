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

const (
	metricsLaneTaskName  = "MetricsMoneyLane"
	optionalLaneTaskName = "MetricsOptionalLane"
	removedTaskName      = "canonical-evm-sweep-reorg-escalation"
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
	// A task an older release scheduled: its row stays behind, and nothing will write it again.
	mustSeed(t, ownerDB, `
		INSERT INTO task_health (task_name, state, cycle_delay_seconds, timeout_seconds, runner_id,
		                         last_started_at, last_success_at, run_count, success_count, created_at, updated_at)
		VALUES (?, 'succeeded', 60, 60, 'old-release', now() - interval '2 hours', now() - interval '2 hours',
		        1, 1, now() - interval '2 hours', now() - interval '2 hours')`, removedTaskName)
	runtimeDB := openRuntimeDatabase(t, ownerDB)
	scheduler := seedLaneHeartbeat(t, runtimeDB, metricsLaneTaskName)
	// Optional lanes skip /readyz but not the alerts: the treasury custody readers are optional.
	cycle := time.Minute
	if err := tasks.Schedule(scheduler, tasks.Task{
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
