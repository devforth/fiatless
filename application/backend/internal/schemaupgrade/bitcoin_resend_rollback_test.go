package schemaupgrade

import (
	"strconv"
	"strings"
	"testing"
)

const bitcoinResendSlug = "_a_bitcoin_payout_resends_its_signed_bytes"

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheBitcoinResendRollbackRestoresTheGuardsItReplaced(t *testing.T) {
	up, down := migrationBySlug(t, bitcoinResendSlug, "up"), migrationBySlug(t, bitcoinResendSlug, "down")
	version, err := strconv.Atoi(up[:strings.Index(up, "_")])
	if err != nil {
		t.Fatal(err)
	}
	earlier := upMigrationsBefore(t, version)
	for _, name := range []string{"validate_new_outbound_broadcast_attempt", "protect_withdrawal_lease_fence"} {
		before, from := "", ""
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
}
