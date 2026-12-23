package xrploutbound

import (
	"context"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// No XRPL sweep needs a gas top-up, so the treasury signs none: a row the api's database password alone wrote stays
// unclaimed, while the payout beside it goes out.
func TestTheXRPLTreasuryNeverSignsAGasTopUp(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, topUp, _ := testutil.ForgeGasTopUp(t, f.db, f.blockchainID, "m/44'/144'/0'/0/777777",
		"rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe", "2")
	node := &reserveNode{balance: 1_000_000_000}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for range 2 {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
	})
	const state = `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`
	if payout, forged := f.scalar(t, state, f.withdrawalID), f.scalar(t, state, topUp); payout != "broadcast/1" ||
		forged != "queued/0" || node.submitted != 1 {
		t.Fatalf("the payout is %s and the top-up %s with %d sent, want the payout alone sent", payout, forged,
			node.submitted)
	}
}
