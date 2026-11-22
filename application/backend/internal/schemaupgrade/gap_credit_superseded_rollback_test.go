package schemaupgrade

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

const gapSupersededSlug = "_a_gap_credit_its_late_chain_effect_repeats_is_reversed"

// The two constraints the version redefines, as the catalog held them before it.
var gapConstraintsBefore = map[string]string{
	"ck_deposit_gap_incidents_status": "CHECK ((status = ANY (ARRAY['open'::text, 'credited'::text, 'resolved'::text])))",
	"ck_deposit_gap_incidents_credit": "CHECK ((((status = 'credited'::text) = (posting_id IS NOT NULL)) AND " +
		"((posting_id IS NULL) = (audit_event_id IS NULL)) AND ((posting_id IS NULL) = (console_audit_event_id IS NULL)) " +
		"AND ((posting_id IS NULL) = (credited_by IS NULL)) AND ((posting_id IS NULL) = (credit_reason IS NULL)) AND " +
		"((credit_tx_hash IS NULL) OR (posting_id IS NOT NULL)) AND ((status <> 'credited'::text) OR " +
		"(kind = 'deposit_gap'::text)) AND ((credited_by IS NULL) OR (btrim(credited_by) <> ''::text)) AND " +
		"((credit_reason IS NULL) OR (btrim(credit_reason) <> ''::text)) AND ((credit_tx_hash IS NULL) OR " +
		"(btrim(credit_tx_hash) <> ''::text))))",
}

// The gap guard and every constraint of the table, as the catalog prints them.
func gapCatalog(t *testing.T, tx *gorm.DB) (string, map[string]string) {
	t.Helper()
	var guard string
	if err := tx.Raw(`SELECT pg_get_functiondef('public.guard_deposit_gap_incident'::regproc)`).Row().
		Scan(&guard); err != nil {
		t.Fatalf("read the gap guard: %v", err)
	}
	var rows []struct{ Name, Definition string }
	if err := tx.Raw(`SELECT conname AS name, pg_get_constraintdef(oid) AS definition FROM pg_constraint
		WHERE conrelid = 'public.deposit_gap_incidents'::regclass`).Scan(&rows).Error; err != nil {
		t.Fatalf("read the gap constraints: %v", err)
	}
	constraints := make(map[string]string, len(rows))
	for _, row := range rows {
		constraints[row.Name] = row.Definition
	}
	return guard, constraints
}

// The arms the version adds to the guard, as its up file spells them: each runs to the END IF at its own indent.
func gapSupersededArms(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(testutil.MigrationsDir(t), migrationBySlug(t, gapSupersededSlug, "up")))
	if err != nil {
		t.Fatal(err)
	}
	var arms []string
	for _, start := range []string{
		"    IF OLD.status = 'credited' AND NEW.status = 'superseded' THEN\n",
		"    IF NEW.status = 'superseded' THEN\n",
	} {
		_, rest, found := strings.Cut(string(raw), start)
		body, _, closed := strings.Cut(rest, "\n    END IF;\n")
		if !found || !closed {
			t.Fatalf("the up file has no arm starting %q", start)
		}
		arms = append(arms, start+body+"\n    END IF;\n")
	}
	return arms
}

// prove-reversible cannot see this: its up-one re-applies the version before the dump. The rollback leaves the guard
// the head's own text without the two arms, the two constraints as they were, and no trace of the reversal's link.
func TestTheGapSupersededRollbackRestoresTheGuardAndConstraintsVerbatim(t *testing.T) {
	t.Cleanup(startPostgres(t))
	up := migrationBySlug(t, gapSupersededSlug, "up")
	version, err := strconv.ParseUint(up[:strings.Index(up, "_")], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	db := testutil.NewPostgresDB(t)
	head, _ := gapCatalog(t, db)
	want := head
	for _, arm := range gapSupersededArms(t) {
		if strings.Count(want, arm) != 1 {
			t.Fatalf("the head's gap guard does not hold the arm once:\n%s\n--- arm:\n%s", head, arm)
		}
		want = strings.Replace(want, arm, "", 1)
	}
	rolledBack := errors.New("rolled back")
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(testutil.ConcatenatedDownMigrationsFrom(t, version)).Error; err != nil {
			return err
		}
		guard, constraints := gapCatalog(t, tx)
		if guard != want {
			t.Errorf("the rollback leaves the guard\n%s\nwant\n%s", guard, want)
		}
		for name, before := range gapConstraintsBefore {
			if constraints[name] != before {
				t.Errorf("the rollback leaves %s as %q, want %q", name, constraints[name], before)
			}
		}
		for _, gone := range []string{"ck_deposit_gap_incidents_superseded", "fk_deposit_gap_incidents_reversal",
			"uq_deposit_gap_incidents_reversal"} {
			if _, kept := constraints[gone]; kept {
				t.Errorf("the rollback keeps %s", gone)
			}
		}
		return rolledBack
	})
	if !errors.Is(err, rolledBack) {
		t.Fatalf("roll back to version %d: %v", version-1, err)
	}
}
