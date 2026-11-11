package schemaupgrade

import (
	"strconv"
	"strings"
	"testing"
)

const rentOverrunSlug = "_rent_past_its_hold_posts_beside_an_incident"

// The definition of name in force before the migration, and the migration that set it.
func definitionBefore(t *testing.T, up string, definition func(*testing.T, string, string) string,
	name string) (string, string) {
	t.Helper()
	version, err := strconv.Atoi(up[:strings.Index(up, "_")])
	if err != nil {
		t.Fatal(err)
	}
	earlier := upMigrationsBefore(t, version)
	for index := len(earlier) - 1; index >= 0; index-- {
		if before := definition(t, migrationText(t, earlier[index]), name); before != "" {
			return before, earlier[index]
		}
	}
	t.Fatalf("no migration before %s defines %s", up, name)
	return "", ""
}

// prove-reversible cannot see this: its up-one re-applies both guards and the CHECK before the dump.
func TestTheRentOverrunRollbackRestoresTheGuardsAndCheckItReplaced(t *testing.T) {
	requireTheRollbackRestores(t, rentOverrunSlug,
		"validate_project_asset_posting_reference", "protect_withdrawal_reservation")
	up := migrationBySlug(t, rentOverrunSlug, "up")
	const kinds = "ck_treasury_incidents_kind"
	before, from := definitionBefore(t, up, checkDefinition, kinds)
	if checkDefinition(t, migrationText(t, up), kinds) == before {
		t.Errorf("%s restates %s without changing it", up, kinds)
	}
	down := migrationText(t, migrationBySlug(t, rentOverrunSlug, "down"))
	if restored := checkDefinition(t, down, kinds); restored != before {
		t.Errorf("the rollback restores %s as\n%s\nwant %s's\n%s", kinds, restored, from, before)
	}
}

// Both guards are long and copied by hand: only what rent past its hold needs may differ.
func TestTheRentOverrunChangesOnlyTheRentArms(t *testing.T) {
	up := migrationBySlug(t, rentOverrunSlug, "up")
	cut := func(guard, start, stop string) string {
		from, to := strings.Index(guard, start), strings.Index(guard, stop)
		if from < 0 || to < from {
			t.Fatalf("no %q before %q in\n%s", start, stop, guard)
		}
		return guard[:from] + guard[to:]
	}
	for name, arms := range map[string][][2]string{
		"validate_project_asset_posting_reference": {
			{"            -- The intent this system signed must have funded the account",
				"            IF public.withdrawal_rent_charged(NEW.withdrawal_id, withdrawal_transaction_id)"},
			{"                   -- Rent posts what the landed transaction charged",
				"               )\n        ) THEN\n            RAISE EXCEPTION 'withdrawal settlement posting requires"},
		},
		"protect_withdrawal_reservation": {
			{"           (posting_amount > NEW.amount AND NOT (", "           posting_source <> 'withdrawal_settlement' OR"},
		},
	} {
		before, from := definitionBefore(t, up, functionDefinition, name)
		after := functionDefinition(t, migrationText(t, up), name)
		for _, arm := range arms {
			before, after = cut(before, arm[0], arm[1]), cut(after, arm[0], arm[1])
		}
		if after != before {
			t.Errorf("%s changes %s beyond its rent arms, against %s's", up, name, from)
		}
	}
}
