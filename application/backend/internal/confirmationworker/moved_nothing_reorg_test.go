package confirmationworker

import (
	"context"
	"testing"
)

// Settles the payout on an inclusion moving valueSun and reorganises it out; "0" is a success that moved nothing.
func settleTronPayoutMoving(t *testing.T, f *tronReorgFixture, valueSun string) {
	t.Helper()
	f.txHash = f.broadcastPayout(t)
	first := f.payoutMovingAt(t, 42, 420_000, true, valueSun)
	f.transactionID = writeAsScanner(t, f.db, f.blockchainID, first)
	f.confirmAt(t, 42)
	if err := f.store.SettleNext(context.Background(), "tron-settler"); err != nil {
		t.Fatalf("settle the Tron withdrawal: %v", err)
	}
	f.rewind(t, first.Block)
}

// A Tron success that moved nothing is a failure through every reorg: what the bytes moved, not the receipt's word,
// says whether they landed otherwise than the payout settled.
func TestATronPayoutThatMovedNothingLandsAsAFailure(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, first, again string
		charged, after     string
	}{
		{"moved nothing, then nothing again", "0", "0", "0.765",
			"failed/protocol_execution_failed off_chain=false confirmed=0 failed=1 incidents=-"},
		{"paid, then moved nothing", "2500000", "0", "3.265",
			"confirmed/- off_chain=false confirmed=1 failed=0 incidents=confirmed_payout_failed:2.5"},
		{"moved nothing, then paid", "0", "2500000", "0.765",
			"failed/protocol_execution_failed off_chain=false confirmed=0 failed=1 incidents=failed_payout_landed:-2.5"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := seedTronNetwork(t)
			settleTronPayoutMoving(t, &f, test.first)
			seedTreasuryWalletOf(t, f.db, f.transactionID, "m/44h/195h/0h/0/0")
			writeAsScanner(t, f.db, f.blockchainID, f.payoutMovingAt(t, 70, 765_000, true, test.again))
			f.confirmAt(t, 70)

			if got := payoutState(t, f.db, f.withdrawalID); got != test.after {
				t.Fatalf("the re-included payout is %q, want %q", got, test.after)
			}
			if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != test.charged {
				t.Fatalf("the re-included payout charges %s, want %s", charged, test.charged)
			}
		})
	}
}
