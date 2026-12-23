package bitcoinoutbound

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// No Bitcoin address needs a gas top-up, so the treasury signs none: a row the api's database password alone wrote
// stays unclaimed, while the payout beside it goes out.
func TestTheBitcoinTreasuryNeverSignsAGasTopUp(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	f.fund(t, nonPalindromicTxID, 1, 900_000)
	stranger, _ := taprootAddress(t, testKey(9))
	_, topUp, _ := testutil.ForgeGasTopUp(t, f.db, f.blockchainID, "m/86'/1'/0'/0/777777", stranger, "0.004")
	node := &stubNode{outcome: SendAccepted}
	f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) { f.cycles(t, worker, 2) })
	const state = `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`
	if payout, forged := f.scalar(t, state, f.withdrawalID), f.scalar(t, state, topUp); payout != "broadcast/1" ||
		forged != "queued/0" || node.calls != 1 {
		t.Fatalf("the payout is %s and the top-up %s with %d sent, want the payout alone sent", payout, forged, node.calls)
	}
}
