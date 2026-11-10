package schemaupgrade

import (
	"strconv"
	"strings"
	"testing"
)

const rentChargedSlug = "_rent_posts_what_the_landed_transaction_charged"

// prove-reversible cannot see this: its up-one re-applies the guard and the CHECK before the dump.
func TestTheRentChargedRollbackRestoresTheGuardAndCheckItReplaced(t *testing.T) {
	requireTheRollbackRestores(t, rentChargedSlug, "validate_project_asset_posting_reference")
	up := migrationBySlug(t, rentChargedSlug, "up")
	version, err := strconv.Atoi(up[:strings.Index(up, "_")])
	if err != nil {
		t.Fatal(err)
	}
	const result = "ck_withdrawal_reservations_result"
	before, from := "", ""
	earlier := upMigrationsBefore(t, version)
	for index := len(earlier) - 1; index >= 0 && before == ""; index-- {
		before, from = checkDefinition(t, migrationText(t, earlier[index]), result), earlier[index]
	}
	if checkDefinition(t, migrationText(t, up), result) == before {
		t.Errorf("%s restates %s without changing it", up, result)
	}
	down := migrationText(t, migrationBySlug(t, rentChargedSlug, "down"))
	if restored := checkDefinition(t, down, result); before == "" || restored != before {
		t.Errorf("the rollback restores %s as\n%s\nwant %s's\n%s", result, restored, from, before)
	}
}

// The posting guard is long and copied by hand: only its rent arm and the rent hold's match may differ.
func TestTheRentChargedGuardChangesOnlyWhatRentPosts(t *testing.T) {
	up := migrationBySlug(t, rentChargedSlug, "up")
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
	outsideRent := func(guard string) string {
		cut := func(text, start, stop string) string {
			from, to := strings.Index(text, start), strings.Index(text, stop)
			if from < 0 || to < from {
				t.Fatalf("no %q before %q in\n%s", start, stop, guard)
			}
			return text[:from] + text[to:]
		}
		guard = cut(guard, "        ELSIF NEW.role = 'rent' THEN\n",
			"            RAISE EXCEPTION 'unsupported withdrawal settlement posting role %'")
		return cut(guard, "                          AND incident.amount = reservation.amount - NEW.amount))) OR\n",
			"               )\n        ) THEN\n            RAISE EXCEPTION 'withdrawal settlement posting requires")
	}
	repaired := functionDefinition(t, migrationText(t, up), "validate_project_asset_posting_reference")
	if outsideRent(repaired) != outsideRent(before) {
		t.Errorf("%s changes the posting guard beyond what rent posts, against %s's:\n%s", up, from, repaired)
	}
}
