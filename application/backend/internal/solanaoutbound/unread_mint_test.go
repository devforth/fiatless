package solanaoutbound

import (
	"context"
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/repositories"

	"github.com/google/uuid"
)

// C-21: one SPL mint whose treasury balance the node did not answer (a 429) returned before the claim and stopped every
// Solana payout, and merely going on would have named that mint's payouts treasury_funds_insufficient, so a funded
// treasury read as underfunded. That mint's payouts now wait unclaimed as a node wait; SOL and the other mint pay.
func TestAMintTheNodeDoesNotAnswerHoldsOnlyItsOwnPayouts(t *testing.T) {
	f, tokens := newSPLFixtureOf(t, 2)
	paid, unread := f.withdrawalID, f.seedWithdrawalOf(t, tokens[1].assetID, destinationPubkey, "1", "wallet_owner")
	// Past the ledger's 100: the ledger's answer needs no node, so it still fails by name at once.
	uncovered := f.seedWithdrawalOf(t, tokens[1].assetID, destinationPubkey, "500", "wallet_owner")
	sol := f.seedWithdrawalOf(t, f.nativeAssetID, destinationPubkey, "0.5", "address")
	node := &treasuryNode{treasury: fundedTreasury, tokens: 1_000_000_000,
		tokenErrs: map[string]error{tokens[1].mint: errors.New("429 Too Many Requests")}}
	state := func(id uuid.UUID) string {
		t.Helper()
		return f.scalar(t, `
			SELECT status || '/' || attempt_count || '/' || COALESCE(last_error, '-') || '/' ||
			       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id)
			  FROM withdrawals AS w WHERE id = ?`, id)
	}
	waiting := func(id uuid.UUID) string {
		t.Helper()
		store, err := repositories.NewSQLExternalAPIStore(f.db, []uuid.UUID{f.blockchainID}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		record, err := store.GetWithdrawal(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if record.WaitingReason == nil {
			return "-"
		}
		return string(*record.WaitingReason)
	}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := 0; cycle < 4; cycle++ {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("cycle %d with one mint unread: %v", cycle, err)
			}
		}
		for name, id := range map[string]uuid.UUID{"SOL": sol, "the answered mint's": paid} {
			if got := state(id); got != "broadcast/1/-/2" {
				t.Fatalf("%s payout is %s, want it broadcast: one mint's read stopped it", name, got)
			}
		}
		if got := state(unread); got != "queued/0/node_not_ready/0" {
			t.Fatalf("the unread mint's payout is %s, want it unclaimed, named node_not_ready, nothing held", got)
		}
		if got := waiting(unread); got != "network_unavailable" {
			t.Fatalf("the merchant reads the unread mint's payout as waiting on %s, want network_unavailable", got)
		}
		if got := state(uncovered); got != "failed/1/insufficient_balance/0" {
			t.Fatalf("the payout its ledger cannot cover is %s, want it failed by name on its first attempt", got)
		}

		node.tokenErrs = nil
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("the mint answers again: %v", err)
		}
	})
	if got := state(unread); got != "broadcast/1/node_not_ready/2" {
		t.Fatalf("the payout once its mint answers is %s, want it broadcast", got)
	}
}
