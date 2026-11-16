package schemaupgrade

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
)

const strandedDeliverySlug = "_a_detected_payment_gives_way_to_its_outcome_and_a_stranded_delivery_dead_letters."

// Found by slug, so a renumbering at merge cannot orphan the test.
func strandedDeliveryMigration(t *testing.T, direction string) (string, int) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*"+strandedDeliverySlug+direction+".sql"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the stranded-delivery %s migration: %v %v", direction, matches, err)
	}
	name := filepath.Base(matches[0])
	version, err := strconv.Atoi(name[:strings.Index(name, "_")])
	if err != nil {
		t.Fatal(err)
	}
	return name, version
}

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheStrandedDeliveryRollbackRestoresEachPriorDefinition(t *testing.T) {
	up, version := strandedDeliveryMigration(t, "up")
	down, _ := strandedDeliveryMigration(t, "down")
	upText, downText := migrationText(t, up), migrationText(t, down)
	earlier := upMigrationsBefore(t, version)
	prior := func(find func(string) string) string {
		for index := len(earlier) - 1; index >= 0; index-- {
			if found := find(migrationText(t, earlier[index])); found != "" {
				return found
			}
		}
		return ""
	}
	before := prior(func(text string) string { return functionDefinition(t, text, "protect_webhook_delivery") })
	if before == "" || functionDefinition(t, upText, "protect_webhook_delivery") == before ||
		functionDefinition(t, downText, "protect_webhook_delivery") != before {
		t.Errorf("the rollback does not restore public.protect_webhook_delivery as it was before version %d", version)
	}
	for _, name := range []string{"webhook_deliveries_status_check", "ck_webhook_deliveries_result"} {
		before := prior(func(text string) string { return checkDefinition(t, text, name) })
		if before == "" || checkDefinition(t, upText, name) == before || checkDefinition(t, downText, name) != before {
			t.Errorf("the rollback does not restore %s as it was before version %d", name, version)
		}
	}
	for _, dropped := range []string{"DROP INDEX public.idx_webhook_deliveries_exhausted;",
		"ALTER TABLE public.webhook_endpoints DROP COLUMN transaction_detected;"} {
		if !strings.Contains(downText, dropped) {
			t.Errorf("the rollback leaves behind what %q drops", dropped)
		}
	}
}

// A delivery an older build put back to pending at its last attempt is dead-lettered by the upgrade, and replay sends it.
func TestUpgradingDeadLettersWhatAnOlderBuildStranded(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)
	down, _ := strandedDeliveryMigration(t, "down")
	up, _ := strandedDeliveryMigration(t, "up")
	mustExec(t, db, migrationText(t, down))

	endpoint, event := uuid.New(), uuid.New()
	mustExec(t, db, `INSERT INTO webhook_endpoints (id, url, created_by) VALUES (?, 'https://merchant.example.com/a', 'test')`,
		endpoint)
	// One instant: a VALUES row computes its columns in the table's order, and published_at comes before created_at.
	mustExec(t, db, `
		INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id, schema_version,
		                           payload, occurred_at, available_at, created_at, published_at)
		VALUES (?, 'test:stranded', 'withdrawal.confirmed', 'withdrawal', ?, 1, '{"fixture": true}', now(), now(), now(),
		        now())`, event, event.String())
	mustExec(t, db, `
		INSERT INTO webhook_deliveries (id, outbox_event_id, webhook_endpoint_id, status, attempt_count, max_attempts,
		                                next_attempt_at, replay_generation, created_at, updated_at)
		VALUES (gen_random_uuid(), ?, ?, 'pending', 0, 1, clock_timestamp(), 0, clock_timestamp(), clock_timestamp())`,
		event, endpoint)
	// Its last attempt's claim, a replica that stopped, and that build's lease recovery, verbatim.
	mustExec(t, db, `
		UPDATE webhook_deliveries
		   SET status = 'delivering', attempt_count = 1, lease_fencing_token = 1, lease_owner = 'older-build',
		       lease_acquired_at = clock_timestamp() - interval '2 minutes',
		       lease_expires_at = clock_timestamp() - interval '1 minute', last_attempt_at = clock_timestamp(),
		       next_attempt_at = NULL, updated_at = clock_timestamp()`)
	mustExec(t, db, `
		UPDATE webhook_deliveries
		   SET status = 'pending', next_attempt_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL,
		       lease_expires_at = NULL,
		       last_error_code = 'delivery_lease_expired',
		       updated_at = clock_timestamp()
		 WHERE status = 'delivering'
		   AND lease_expires_at <= clock_timestamp()`)

	mustExec(t, db, migrationText(t, up))
	var stranded struct {
		ID     uuid.UUID
		Status string
		Code   string
		Ended  bool
	}
	if err := db.Raw(`SELECT id, status, last_error_code AS code, terminal_at IS NOT NULL AND next_attempt_at IS NULL AS ended
		FROM webhook_deliveries`).Scan(&stranded).Error; err != nil || stranded.Status != "failed" ||
		stranded.Code != "delivery_lease_expired" || !stranded.Ended {
		t.Fatalf("after the upgrade the stranded delivery is %+v (err %v), want dead-lettered", stranded, err)
	}
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := repositories.NewSQLExternalAPIStore(runtime, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		replay, created, err := store.ReplayWebhookDelivery(t.Context(), stranded.ID, "operator")
		if err != nil || !created || replay.Status != "pending" {
			t.Fatalf("replay the dead-lettered delivery: %+v created %t, err %v", replay, created, err)
		}
	})
}
