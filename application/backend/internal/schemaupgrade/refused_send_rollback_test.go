package schemaupgrade

import (
	"strconv"
	"strings"
	"testing"
)

const (
	refusedSendSlug        = "_a_refused_payout_send_names_why_and_spends_no_attempt"
	treasuryRaceRefundSlug = "_a_tron_payout_that_lost_a_treasury_race_spends_no_attempt"
)

func TestTheTreasuryRaceRefundRollbackRestoresTheFence(t *testing.T) {
	requireTheRollbackRestores(t, treasuryRaceRefundSlug, withdrawalLeaseFence)
}

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheRefusedSendRollbackRestoresEachPriorDefinition(t *testing.T) {
	up, down := migrationBySlug(t, refusedSendSlug, "up"), migrationBySlug(t, refusedSendSlug, "down")
	version, err := strconv.Atoi(up[:strings.Index(up, "_")])
	if err != nil {
		t.Fatal(err)
	}
	upText, downText := migrationText(t, up), migrationText(t, down)
	earlier := upMigrationsBefore(t, version)
	for _, name := range []string{"protect_withdrawal_lease_fence", "protect_outbound_reconciliation_case"} {
		before, from := "", ""
		for index := len(earlier) - 1; index >= 0 && before == ""; index-- {
			before, from = functionDefinition(t, migrationText(t, earlier[index]), name), earlier[index]
		}
		if before == "" {
			t.Fatalf("no migration before %s defines public.%s", up, name)
		}
		if functionDefinition(t, upText, name) == before {
			t.Errorf("%s restates public.%s without changing it", up, name)
		}
		if restored := functionDefinition(t, downText, name); restored != before {
			t.Errorf("the rollback does not restore public.%s as %s left it:\n%s", name, from, restored)
		}
	}
}
