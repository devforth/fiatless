package schemaupgrade

import (
	"strconv"
	"strings"
	"testing"
)

const reinclusionOutcomeSlug = "_a_payout_takes_the_outcome_of_its_reinclusion"

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheReinclusionOutcomeRollbackRestoresEachPriorGuard(t *testing.T) {
	up := migrationBySlug(t, reinclusionOutcomeSlug, "up")
	version, err := strconv.Atoi(up[:strings.Index(up, "_")])
	if err != nil {
		t.Fatal(err)
	}
	upText := migrationText(t, up)
	downText := migrationText(t, migrationBySlug(t, reinclusionOutcomeSlug, "down"))
	earlier := upMigrationsBefore(t, version)
	for _, name := range []string{
		"protect_withdrawal_identity_and_lifecycle", "protect_withdrawal_reservation",
		"protect_outbound_canonical_reorg_case",
	} {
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
