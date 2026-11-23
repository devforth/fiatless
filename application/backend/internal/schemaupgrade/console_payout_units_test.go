package schemaupgrade

import (
	"fmt"
	"testing"
)

// A payout's unit on the Payouts list and Home's Latest (resources/withdrawals.ts SYMBOL_SQL), as fiatless_admin reads
// it, names every asset, including one no wallet holds: the balance view it read before had no row for that asset, so
// such a payout showed a bare amount.
func TestAPayoutNamesTheUnitOfAnAssetNoWalletHolds(t *testing.T) {
	t.Cleanup(startPostgres(t))
	f := seedBalanceFixture(t, "tron", "2b6653dc", "TPayoutUnitConsoleWalletAddress001")
	token := f.tokenCoin(t, "PUNT")

	rows := caseRead(t, f.db, consoleSQL(t, "resources/withdrawals.ts", "SYMBOL_SQL"),
		"{"+f.assetID.String()+","+token.String()+"}")
	units := map[string]string{}
	for _, row := range rows {
		units[fmt.Sprint(row["id"])] = fmt.Sprint(row["symbol"])
	}
	if len(rows) != 2 || units[f.assetID.String()] != "BVC" || units[token.String()] != "PUNT" {
		t.Fatalf("payout units = %v, want %s as BVC and the unheld %s as PUNT", units, f.assetID, token)
	}
}
