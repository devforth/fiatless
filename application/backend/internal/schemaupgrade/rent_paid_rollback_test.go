package schemaupgrade

import (
	"strconv"
	"strings"
	"testing"
)

const rentPaidSlug = "_rent_posts_only_on_the_transaction_that_paid_it"

// prove-reversible cannot see this: its up-one re-applies the guard before the dump.
func TestTheRentPaidRollbackRestoresTheGuardItReplaced(t *testing.T) {
	requireTheRollbackRestores(t, rentPaidSlug, "validate_project_asset_posting_reference")
	down := migrationText(t, migrationBySlug(t, rentPaidSlug, "down"))
	if !strings.Contains(down, "DROP FUNCTION public.withdrawal_rent_charged(uuid, uuid);") {
		t.Error("the rollback leaves public.withdrawal_rent_charged behind")
	}
}

// The posting guard is long and copied by hand: only its rent arm may differ from the version it replaces.
func TestTheRentPaidGuardChangesOnlyItsRentArm(t *testing.T) {
	up := migrationBySlug(t, rentPaidSlug, "up")
	version, err := strconv.Atoi(up[:strings.Index(up, "_")])
	if err != nil {
		t.Fatal(err)
	}
	before, from := "", ""
	earlier := upMigrationsBefore(t, version)
	for index := len(earlier) - 1; index >= 0 && before == ""; index-- {
		before = functionDefinition(t, migrationText(t, earlier[index]), "validate_project_asset_posting_reference")
		from = earlier[index]
	}
	outsideRentArm := func(guard string) string {
		start := strings.Index(guard, "        ELSIF NEW.role = 'rent' THEN\n")
		stop := strings.Index(guard, "            RAISE EXCEPTION 'unsupported withdrawal settlement posting role %'")
		if start < 0 || stop < start {
			t.Fatalf("no rent arm in\n%s", guard)
		}
		return guard[:start] + guard[stop:]
	}
	repaired := functionDefinition(t, migrationText(t, up), "validate_project_asset_posting_reference")
	if outsideRentArm(repaired) != outsideRentArm(before) {
		t.Errorf("%s changes the posting guard outside its rent arm, against %s's:\n%s", up, from, repaired)
	}
}
