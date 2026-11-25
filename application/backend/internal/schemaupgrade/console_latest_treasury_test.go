package schemaupgrade

import (
	"fmt"
	"testing"
)

// Home's Latest with Include treasury: as the console's role reads it, the treasury's own movements in and out, and
// never a payout's debit, a sweep's credit or the coins a sweep was given.
func TestHomeLatestListsOnlyTheTreasurysOwnMovements(t *testing.T) {
	t.Cleanup(startPostgres(t))
	f := seedPaymentFixture(t, "tron", "2b6653dc", "TConsoleLatestTreasury00000000001", "TConsoleLatestDeposit000000000001")
	networks := "{" + f.blockchainID.String() + "}"
	read := func() []string {
		var rows []string
		for _, row := range asConsole(t, f.db, consoleSQL(t, "api/overview.ts", "LATEST_TREASURY_SQL"), networks) {
			rows = append(rows, fmt.Sprintf("%v %v", row["amount"], row["state"]))
		}
		return rows
	}
	if got := read(); len(got) != 0 {
		t.Fatalf("an empty treasury lists %q", got)
	}

	f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", f.walletAddress, "5")
	f.confirmedPayout(t, f.assetID, "1", "2026-11-21T10:00:00Z")
	sweep := f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", f.depositAddress, "-2")
	f.effectOn(t, sweep, 1, "balance_delta", f.walletAddress, "2")
	gas := f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", f.walletAddress, "-0.1")
	f.effectOn(t, gas, 1, "balance_delta", f.depositAddress, "0.1")
	f.effect(t, "confirming", "canonical", "confirmed", "balance_delta", f.walletAddress, "-0.25")

	// Newest first: money that left outside a payout, then the top-up.
	if got, want := read(), []string{"-0.25 confirming", "5 confirmed"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("Latest's treasury rows = %q, want %q", got, want)
	}
	// Another mode's networks are none of this console's.
	if got := asConsole(t, f.db, consoleSQL(t, "api/overview.ts", "LATEST_TREASURY_SQL"), "{}"); len(got) != 0 {
		t.Errorf("no network asked, yet %d rows", len(got))
	}
}
