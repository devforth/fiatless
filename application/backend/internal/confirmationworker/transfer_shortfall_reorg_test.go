package confirmationworker

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A failed payout whose bytes landed again as a success its token skimmed, or whose transfer is neither paid nor short:
// the treasury paid, so one incident names it, nothing waits for a ruling, and none is taken.
func TestAFailedPayoutThatLandsShortIsNamedAndTakesNoRuling(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		again func(t *testing.T, f tronReorgFixture) canonical.Transaction
	}{
		{"short", func(t *testing.T, f tronReorgFixture) canonical.Transaction {
			landing := f.payoutAt(t, 70, 765_000, true)
			skimmed := 0
			for event := range landing.Events {
				for index, effect := range landing.Events[event].Effects {
					if effect.Address != f.signer.Address() && effect.Amount.Coefficient().Sign() > 0 {
						landing.Events[event].Effects[index].Amount = testutil.MustParseExactAmount("2.4")
						landing.Events[event].Effects[index].RawAmount = "2400000"
						skimmed++
					}
				}
			}
			if skimmed != 1 {
				t.Fatalf("premise: skimmed %d credits, want the destination's one", skimmed)
			}
			return landing
		}},
		// 2.4 of the payout's 2.5 left the treasury and reached the destination.
		{"unclear", func(t *testing.T, f tronReorgFixture) canonical.Transaction {
			return f.payoutMovingAt(t, 70, 765_000, true, "2400000")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := seedTronNetwork(t)
			first := settleTronPayout(t, &f, 42, 420_000, false)
			seedTreasuryWalletOf(t, f.db, f.transactionID, "m/44h/195h/0h/0/0")
			f.rewind(t, first.Block)
			writeAsScanner(t, f.db, f.blockchainID, test.again(t, f))
			f.confirmAt(t, 70)

			if got, want := payoutState(t, f.db, f.withdrawalID), "failed/protocol_execution_failed off_chain=false "+
				"confirmed=0 failed=1 incidents=failed_payout_landed:-2.5"; got != want {
				t.Fatalf("the payout is %q, want %q", got, want)
			}
			opstest.RequireRefusal(t, ruleAsRuntime(t, f, "delivered"), ops.PayoutEnded, "rule a settled payout that landed again")
		})
	}
}

// Rules what the refused payout's own transaction did, by the button that says it.
func ruleAsRuntime(t *testing.T, f tronReorgFixture, outcome string) error {
	t.Helper()
	if outcome == "failed" {
		_, err := opstest.Fail(t, f.db, f.withdrawalID)
		return err
	}
	_, err := opstest.PaidBy(t, f.db, f.withdrawalID, f.txHash)
	return err
}
