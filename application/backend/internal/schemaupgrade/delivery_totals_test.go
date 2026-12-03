package schemaupgrade

import (
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

const deliveryTotalsSlug = "_final_webhook_deliveries_are_counted_as_they_end_and_expire_after_the_replay_window."

// Found by slug, so a renumbering at merge cannot orphan the test.
func deliveryTotalsMigration(t *testing.T, direction string) (string, int) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*"+deliveryTotalsSlug+direction+".sql"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the delivery-totals %s migration: %v %v", direction, matches, err)
	}
	name := filepath.Base(matches[0])
	version, err := strconv.Atoi(name[:strings.Index(name, "_")])
	if err != nil {
		t.Fatal(err)
	}
	return name, version
}

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheDeliveryTotalsRollbackRestoresEachPriorDefinition(t *testing.T) {
	up, version := deliveryTotalsMigration(t, "up")
	down, _ := deliveryTotalsMigration(t, "down")
	upText, downText := migrationText(t, up), migrationText(t, down)
	earlier := upMigrationsBefore(t, version)
	var before string
	for index := len(earlier) - 1; index >= 0 && before == ""; index-- {
		before = functionDefinition(t, migrationText(t, earlier[index]), "protect_webhook_delivery")
	}
	if before == "" || functionDefinition(t, upText, "protect_webhook_delivery") == before ||
		functionDefinition(t, downText, "protect_webhook_delivery") != before {
		t.Errorf("the rollback does not restore public.protect_webhook_delivery as it was before version %d", version)
	}
	for _, undone := range []string{
		"REVOKE DELETE ON public.webhook_deliveries FROM fiatless_runtime;",
		"DROP INDEX public.idx_webhook_deliveries_replayed_from;",
		"DROP INDEX public.idx_webhook_deliveries_ended;",
		"DROP TRIGGER webhook_deliveries_ended_total ON public.webhook_deliveries;",
		"DROP FUNCTION public.count_ended_webhook_delivery();",
		"DROP TABLE public.webhook_delivery_totals;",
	} {
		if !strings.Contains(downText, undone) {
			t.Errorf("the rollback leaves behind what %q undoes", undone)
		}
	}
}

// What failed before the upgrade is counted by it; the api's role then counts what fails after.
func TestUpgradingCountsTheDeliveriesThatAlreadyEnded(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	down, _ := deliveryTotalsMigration(t, "down")
	up, _ := deliveryTotalsMigration(t, "up")
	beforeOldSweepSchemaDrop(t, db)
	mustExec(t, db, migrationText(t, down))

	// Below the amount trim an endpoint still names its registering key: a default names it, as the INSERT audit reads
	// the head's columns.
	mustExec(t, db, `ALTER TABLE webhook_endpoints ALTER COLUMN created_by SET DEFAULT 'test'`)
	mustExec(t, db, `INSERT INTO webhook_endpoints (id, url) VALUES (gen_random_uuid(),
		'https://merchant.example.com/a')`)
	for range 3 {
		event := uuid.New()
		mustExec(t, db, `
			INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id,
			                           payload, occurred_at, created_at, published_at)
			VALUES (?, ?, 'payout.confirmed', 'withdrawal', ?, '{"fixture": true}', now(), now(), now())`,
			event, "test:"+event.String(), event.String())
		mustExec(t, db, `
			INSERT INTO webhook_deliveries (id, outbox_event_id, webhook_endpoint_id, status, attempt_count,
			                                next_attempt_at, replay_generation, created_at, updated_at)
			SELECT gen_random_uuid(), ?, id, 'pending', 0, clock_timestamp(), 0, clock_timestamp(), clock_timestamp()
			  FROM webhook_endpoints`, event)
	}
	claim := `
		UPDATE webhook_deliveries
		   SET status = 'delivering', attempt_count = 1, lease_fencing_token = 1, lease_owner = 'test',
		       lease_acquired_at = clock_timestamp(), lease_expires_at = clock_timestamp() + interval '1 minute',
		       last_attempt_at = clock_timestamp(), next_attempt_at = NULL, updated_at = clock_timestamp()
		 WHERE id = (SELECT id FROM webhook_deliveries WHERE status = 'pending' ORDER BY id LIMIT 1)`
	deliver := `
		UPDATE webhook_deliveries
		   SET status = 'delivered', last_status_code = 200, delivered_at = clock_timestamp(),
		       terminal_at = clock_timestamp(), lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE status = 'delivering'`
	fail := `
		UPDATE webhook_deliveries
		   SET status = 'failed', last_status_code = 500, last_error_code = 'endpoint_rejected',
		       terminal_at = clock_timestamp(), lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE status = 'delivering'`
	mustExec(t, db, claim)
	mustExec(t, db, deliver)
	mustExec(t, db, claim)
	mustExec(t, db, fail)

	mustExec(t, db, migrationText(t, up))
	totals := func() map[string]int64 {
		t.Helper()
		var rows []struct {
			Status string
			Total  int64
		}
		if err := db.Raw(`SELECT status, sum(total)::bigint AS total FROM webhook_delivery_totals GROUP BY status`).
			Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		counted := map[string]int64{}
		for _, row := range rows {
			counted[row.Status] = row.Total
		}
		return counted
	}
	if got, want := totals(), map[string]int64{"failed": 1}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after the upgrade the totals are %v, want the delivery that had failed %v", got, want)
	}
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		mustExec(t, runtime, claim)
		mustExec(t, runtime, fail)
	})
	if got, want := totals(), map[string]int64{"failed": 2}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after the api's role failed one more the totals are %v, want %v", got, want)
	}
}
