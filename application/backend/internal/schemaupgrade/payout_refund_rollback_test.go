package schemaupgrade

import (
	"strconv"
	"strings"
	"testing"
)

const payoutRefundSlug = "_a_node_that_did_not_answer_spends_no_payout_attempt"

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestThePayoutRefundRollbackRestoresTheFenceItReplaced(t *testing.T) {
	const name = "protect_withdrawal_lease_fence"
	up, down := migrationBySlug(t, payoutRefundSlug, "up"), migrationBySlug(t, payoutRefundSlug, "down")
	version, err := strconv.Atoi(up[:strings.Index(up, "_")])
	if err != nil {
		t.Fatal(err)
	}
	before, from := "", ""
	earlier := upMigrationsBefore(t, version)
	for index := len(earlier) - 1; index >= 0 && before == ""; index-- {
		before, from = functionDefinition(t, migrationText(t, earlier[index]), name), earlier[index]
	}
	if before == "" {
		t.Fatalf("no migration before %s defines public.%s", up, name)
	}
	if functionDefinition(t, migrationText(t, up), name) == before {
		t.Errorf("%s restates public.%s without changing it", up, name)
	}
	if restored := functionDefinition(t, migrationText(t, down), name); restored != before {
		t.Errorf("the rollback does not restore public.%s as %s left it:\n%s", name, from, restored)
	}
}
