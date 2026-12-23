package solanaoutbound

import (
	"context"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// No Solana sweep needs a gas top-up (the treasury pays its fee), so the treasury signs none: a row the api's database
// password alone wrote stays unclaimed, while the payout beside it goes out.
func TestTheSolanaTreasuryNeverSignsAGasTopUp(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, topUp, _ := testutil.ForgeGasTopUp(t, f.db, f.blockchainID, "m/44'/501'/0'/0'/777777'",
		"SysvarRent111111111111111111111111111111111", "2")
	node := &treasuryNode{treasury: fundedTreasury}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for range 2 {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
	})
	const state = `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`
	if payout, forged := f.scalar(t, state, f.withdrawalID), f.scalar(t, state, topUp); payout != "broadcast/1" ||
		forged != "queued/0" || node.sent != 1 {
		t.Fatalf("the payout is %s and the top-up %s with %d sent, want the payout alone sent", payout, forged, node.sent)
	}
}
