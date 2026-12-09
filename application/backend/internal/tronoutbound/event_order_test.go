package tronoutbound

import (
	"slices"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A block holds the payout's transaction short of its depth: it says confirming then, and its outcome only at the
// depth, from a later pass; a merchant applying the docs' rule still ends at the outcome.
func TestATronPayoutSaysConfirmingFromItsInclusionAndItsOutcomeAtTheDepth(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		succeeded      bool
		outcome, state string
	}{
		{succeeded: true, outcome: "payout.confirmed", state: "confirmed"},
		{succeeded: false, outcome: "payout.failed", state: "failed"},
	} {
		t.Run(test.state, func(t *testing.T) {
			f := newAdoptionFixture(t)
			f.runShipped(t, &treasuryNode{trx: plentySun, tokens: plentySun}, 1)
			txHash := f.text(t, `SELECT tx_hash FROM signed_transaction_intents WHERE withdrawal_id = ?`, f.withdrawalID)
			f.observeDetected(t, txHash, 1_000_000, test.succeeded)
			f.settleWithShippedDefaults(t)

			events := `SELECT COALESCE(string_agg(event_type, ',' ORDER BY created_at), '') FROM outbox_events
				WHERE aggregate_id = ?::text AND event_type IN ('payout.confirming', 'payout.confirmed', 'payout.failed')`
			linked := `SELECT withdrawal.status || ' ' || (withdrawal.chain_transaction_id = landed.id)
				  FROM withdrawals AS withdrawal JOIN chain_transactions AS landed ON landed.tx_hash = withdrawal.tx_hash
				 WHERE withdrawal.id = ?`
			if got := f.text(t, linked, f.withdrawalID); got != "confirming true" || f.activeHolds(t) != 2 {
				t.Fatalf("in a block short of its depth the payout is %q with %d holds, want confirming on its "+
					"transaction with both holds", got, f.activeHolds(t))
			}
			if got := f.text(t, events, f.withdrawalID); got != "payout.confirming" {
				t.Fatalf("in a block short of its depth the payout announced %q, want payout.confirming alone", got)
			}

			f.confirmIncluded(t, txHash)
			f.settleWithShippedDefaults(t)
			if got := f.text(t, events, f.withdrawalID); got != "payout.confirming,"+test.outcome {
				t.Fatalf("at the depth the payout announced %s, want confirming and then %s", got, test.outcome)
			}
			want := []string{test.outcome + "/" + test.state}
			if got := testutil.MerchantEndStates(t, f.db, "withdrawal", f.withdrawalID.String()); !slices.Equal(got, want) {
				t.Fatalf("a merchant applying the docs' rule ends at %v, want only %v", got, want)
			}
		})
	}
}

// What the live scanner writes for a transaction in a block short of its policy's depth.
func (f adoptionFixture) observeDetected(t *testing.T, txHash string, feeSun int64, succeeded bool) {
	t.Helper()
	f.observeOutcome(t, txHash, feeSun, succeeded)
	mustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = 'detected', confirmed_at = NULL, current_confirmation_count = 0,
		       remaining_confirmation_count = required_confirmation_count, progress_percent = 0
		 WHERE blockchain_id = ? AND tx_hash = ?`, f.blockchainID, txHash)
}

// The confirmation worker's pass that finds it at its depth.
func (f adoptionFixture) confirmIncluded(t *testing.T, txHash string) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = 'confirmed', confirmed_at = now(), current_confirmation_count = required_confirmation_count,
		       remaining_confirmation_count = 0, progress_percent = 100
		 WHERE blockchain_id = ? AND tx_hash = ?`, f.blockchainID, txHash)
}
