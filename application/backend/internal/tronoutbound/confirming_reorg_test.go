package tronoutbound

import (
	"context"
	"testing"
	"time"
)

// A reorg takes the block of a payout that said confirming: the lane returns it to broadcast, unlinked, and once its
// window closes the absence proof sends it again and ends the reorg case, as for one never linked.
func TestAPayoutAReorgTookAfterItsInclusionWaitsAsBroadcastAndIsSentAgain(t *testing.T) {
	f := newAdoptionFixture(t)
	prepared := f.signAccepted(t, 2*time.Second)
	f.includeDetected(t, prepared.TxHash)
	f.settleAsRuntime(t)
	state := `SELECT status || ' ' || (chain_transaction_id IS NOT NULL) FROM withdrawals WHERE id = ?`
	if got := f.text(t, state, f.withdrawalID); got != "confirming true" {
		t.Fatalf("in a block the payout is %q, want confirming on its transaction", got)
	}

	f.reverse(t, prepared.TxHash)
	if got := f.text(t, `SELECT former_withdrawal_status FROM outbound_canonical_reorg_cases WHERE withdrawal_id = ?`,
		f.withdrawalID); got != "confirming" {
		t.Fatalf("the reorg case remembers the payout as %q, want confirming", got)
	}
	f.settleAsRuntime(t)
	if got := f.text(t, state, f.withdrawalID); got != "broadcast false" || f.activeHolds(t) != 2 {
		t.Fatalf("after the reorg the payout is %q with %d holds, want broadcast, unlinked, with both holds",
			got, f.activeHolds(t))
	}

	f.waitForExpiry(t, prepared.Expiration)
	f.makeReady(t)
	node := &treasuryNode{trx: plentySun}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.RecoverExpired(context.Background()); err != nil {
			t.Fatalf("recover the reorged-out payout: %v", err)
		}
		f.makeReady(t)
		f.cycle(t, worker, 1)
	})
	if got, want := f.reorgCase(t), "resolved expired_without_inclusion by worker:tron-treasury frozen=0"; got != want {
		t.Fatalf("the reorg case is %q, want %q", got, want)
	}
	if got := f.text(t, `SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "broadcast" ||
		node.sent != 1 || f.text(t, `SELECT tx_hash FROM withdrawals WHERE id = ?`, f.withdrawalID) == prepared.TxHash {
		t.Fatalf("the payout is %s after %d sends, want sent again under new bytes", got, node.sent)
	}
}

// Settlement's pass, as the runtime role runs it: it links what a block holds before it settles what is deep enough.
func (f adoptionFixture) settleAsRuntime(t *testing.T) {
	t.Helper()
	f.asRuntime(t, stubNode{}, func(_ *Store, worker *Worker) {
		if err := worker.SettleNext(context.Background()); err != nil {
			t.Fatalf("settle: %v", err)
		}
	})
}
