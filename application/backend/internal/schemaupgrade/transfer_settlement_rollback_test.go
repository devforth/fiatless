package schemaupgrade

import (
	"strconv"
	"strings"
	"testing"
)

const transferSettlementSlug = "_every_payout_settles_on_its_transfer"

// prove-reversible cannot see this: its up-one re-applies the migration before the dump.
func TestTheTransferSettlementRollbackRestoresEachPriorDefinition(t *testing.T) {
	requireTheRollbackRestores(t, transferSettlementSlug,
		"validate_project_asset_posting_reference", "withdrawal_transfer_delivered", "withdrawal_transaction_outcome")

	up := migrationBySlug(t, transferSettlementSlug, "up")
	version, err := strconv.Atoi(up[:strings.Index(up, "_")])
	if err != nil {
		t.Fatal(err)
	}
	before, from := "", ""
	earlier := upMigrationsBefore(t, version)
	for index := len(earlier) - 1; index >= 0 && before == ""; index-- {
		before, from = checkDefinition(t, migrationText(t, earlier[index]), "ck_treasury_incidents_kind"), earlier[index]
	}
	down := migrationText(t, migrationBySlug(t, transferSettlementSlug, "down"))
	if restored := checkDefinition(t, down, "ck_treasury_incidents_kind"); before == "" || restored != before {
		t.Errorf("the rollback restores ck_treasury_incidents_kind as\n%s\nwant %s's\n%s", restored, from, before)
	}
	for _, dropped := range []string{
		"DROP TABLE public.withdrawal_settlement_rulings;",
		"DROP FUNCTION public.withdrawal_transfer_movement(uuid, uuid);",
		"DROP FUNCTION public.withdrawal_transfer_shortfall(uuid, uuid);",
	} {
		if !strings.Contains(down, dropped) {
			t.Errorf("the rollback leaves behind what %q drops", dropped)
		}
	}
}

// The posting guard is long and copied by hand: only its principal arm may differ from the version it replaces.
func TestTheTransferSettlementGuardChangesOnlyItsPrincipalArm(t *testing.T) {
	up := migrationBySlug(t, transferSettlementSlug, "up")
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
	outsidePrincipalArm := func(guard string) string {
		start := strings.Index(guard, "        IF NEW.role = 'principal' THEN\n")
		stop := strings.Index(guard, "        ELSIF NEW.role = 'network_fee' THEN\n")
		if start < 0 || stop < start {
			t.Fatalf("no principal arm in\n%s", guard)
		}
		return guard[:start] + guard[stop:]
	}
	repaired := functionDefinition(t, migrationText(t, up), "validate_project_asset_posting_reference")
	if outsidePrincipalArm(repaired) != outsidePrincipalArm(before) {
		t.Errorf("%s changes the posting guard outside its principal arm, against %s's:\n%s", up, from, repaired)
	}
}
