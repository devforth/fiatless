package schemaupgrade

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gorm.io/gorm"

	"fiatless/internal/testutil"
	"fiatless/internal/webhooks"
)

const (
	strandedDeliverySlug = "_a_detected_payment_gives_way_to_its_outcome_and_a_stranded_delivery_dead_letters."
	webhookEventsSlug    = "_each_webhook_endpoint_chooses_its_events."
)

// Found by slug, so a renumbering at merge cannot orphan the test.
func migrationFileBySlug(t *testing.T, slug, direction string) (string, int) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*"+slug+direction+".sql"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the %s %s migration: %v %v", slug, direction, matches, err)
	}
	name := filepath.Base(matches[0])
	version, err := strconv.Atoi(name[:strings.Index(name, "_")])
	if err != nil {
		t.Fatal(err)
	}
	return name, version
}

// The last definition an up before the version gave, by find.
func priorDefinition(t *testing.T, version int, find func(string) string) string {
	t.Helper()
	earlier := upMigrationsBefore(t, version)
	for index := len(earlier) - 1; index >= 0; index-- {
		if found := find(migrationText(t, earlier[index])); found != "" {
			return found
		}
	}
	return ""
}

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheStrandedDeliveryRollbackRestoresEachPriorDefinition(t *testing.T) {
	up, version := migrationFileBySlug(t, strandedDeliverySlug, "up")
	down, _ := migrationFileBySlug(t, strandedDeliverySlug, "down")
	upText, downText := migrationText(t, up), migrationText(t, down)
	before := priorDefinition(t, version, func(text string) string { return functionDefinition(t, text, "protect_webhook_delivery") })
	if before == "" || functionDefinition(t, upText, "protect_webhook_delivery") == before ||
		functionDefinition(t, downText, "protect_webhook_delivery") != before {
		t.Errorf("the rollback does not restore public.protect_webhook_delivery as it was before version %d", version)
	}
	for _, name := range []string{"webhook_deliveries_status_check", "ck_webhook_deliveries_result"} {
		before := priorDefinition(t, version, func(text string) string { return checkDefinition(t, text, name) })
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

// The events rollback puts back the quota of 20, the stranded-delivery arm and the reason code's CHECK verbatim.
func TestTheWebhookEventsRollbackRestoresEachPriorDefinition(t *testing.T) {
	up, version := migrationFileBySlug(t, webhookEventsSlug, "up")
	down, _ := migrationFileBySlug(t, webhookEventsSlug, "down")
	upText, downText := migrationText(t, up), migrationText(t, down)
	for _, name := range []string{"protect_webhook_delivery", "enforce_webhook_endpoint_quota"} {
		before := priorDefinition(t, version, func(text string) string { return functionDefinition(t, text, name) })
		if before == "" || functionDefinition(t, upText, name) == before || functionDefinition(t, downText, name) != before {
			t.Errorf("the rollback does not restore public.%s as it was before version %d", name, version)
		}
	}
	before := priorDefinition(t, version, func(text string) string {
		return checkDefinition(t, text, "ck_webhook_endpoints_disabled")
	})
	if before == "" || checkDefinition(t, downText, "ck_webhook_endpoints_disabled") != before {
		t.Errorf("the rollback does not restore ck_webhook_endpoints_disabled as it was before version %d", version)
	}
	for _, restored := range []string{
		"CREATE INDEX idx_webhook_deliveries_exhausted ON public.webhook_deliveries (id)",
		"ADD CONSTRAINT uq_webhook_endpoints_url UNIQUE (url);",
		"ADD COLUMN transaction_detected boolean DEFAULT true NOT NULL",
		"ADD COLUMN disabled_reason_code character varying(100)",
	} {
		if !strings.Contains(downText, restored) {
			t.Errorf("the rollback does not put back %q", restored)
		}
	}
}

// An endpoint that left out transaction.detected keeps every other type as its list; one that took it takes every type,
// so a type added later reaches it.
func TestTheEventsUpgradeKeepsWhatEachEndpointReceived(t *testing.T) {
	up, version := migrationFileBySlug(t, webhookEventsSlug, "up")
	upBody := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(migrationText(t, up)), "BEGIN;"))
	upBody = strings.TrimSpace(strings.TrimSuffix(upBody, "COMMIT;"))
	db := testutil.NewPostgresDB(t)
	rolledBack := errors.New("rolled back")
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(testutil.ConcatenatedDownMigrationsFrom(t, uint64(version))).Error; err != nil {
			return err
		}
		// These columns are gone at the head, so the opt-out is an UPDATE and the registering key a default: the INSERT
		// audit reads the head's columns.
		mustExec(t, tx, `ALTER TABLE webhook_endpoints ALTER COLUMN created_by SET DEFAULT 'test'`)
		mustExec(t, tx, `INSERT INTO webhook_endpoints (id, url) VALUES
			(gen_random_uuid(), 'https://merchant.example.com/all'),
			(gen_random_uuid(), 'https://merchant.example.com/quiet')`)
		mustExec(t, tx, `UPDATE webhook_endpoints SET transaction_detected = false
			WHERE url = 'https://merchant.example.com/quiet'`)
		if err := tx.Exec(upBody).Error; err != nil {
			return err
		}
		var got []string
		if err := tx.Raw(`SELECT coalesce(to_json(events)::text, 'every type') FROM webhook_endpoints ORDER BY url`).
			Scan(&got).Error; err != nil {
			return err
		}
		// A type added after this upgrade reaches only the endpoints that take every type.
		others, err := json.Marshal(slices.DeleteFunc(slices.Clone(webhooks.EventTypes), func(eventType string) bool {
			return eventType == webhooks.DetectedEvent || eventType == "wallet.deposit_credit_reversed" ||
				eventType == "payout.needs_approval"
		}))
		if err != nil {
			return err
		}
		if want := []string{"every type", string(others)}; !slices.Equal(got, want) {
			t.Errorf("after the upgrade the endpoints receive %q, want %q", got, want)
		}
		return rolledBack
	})
	if !errors.Is(err, rolledBack) {
		t.Fatalf("roll back below version %d and upgrade again: %v", version, err)
	}
}
