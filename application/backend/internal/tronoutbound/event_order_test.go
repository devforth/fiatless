package tronoutbound

import (
	"slices"
	"testing"

	"fiatless/internal/testutil"
)

// Confirming and its outcome share the settlement's transaction; a merchant must still end at the outcome.
func TestATronPayoutSettledInOneStepEndsAtItsOutcomeInEveryDeliveryOrder(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		succeeded      bool
		outcome, state string
	}{
		{succeeded: true, outcome: "withdrawal.confirmed", state: "confirmed"},
		{succeeded: false, outcome: "withdrawal.failed", state: "failed"},
	} {
		t.Run(test.state, func(t *testing.T) {
			f := newAdoptionFixture(t)
			f.runShipped(t, &treasuryNode{trx: plentySun, tokens: plentySun}, 1)
			txHash := f.text(t, `SELECT tx_hash FROM signed_transaction_intents WHERE withdrawal_id = ?`, f.withdrawalID)
			f.observeOutcome(t, txHash, 1_000_000, test.succeeded)
			f.settleWithShippedDefaults(t)

			if got := f.text(t, `SELECT string_agg(event_type, ',' ORDER BY created_at) FROM outbox_events
				WHERE aggregate_id = ?::text AND event_type IN ('withdrawal.confirming', 'withdrawal.confirmed',
				                                              'withdrawal.failed')`, f.withdrawalID); got !=
				"withdrawal.confirming,"+test.outcome {
				t.Fatalf("premise: the settlement wrote %s, want confirming and then its outcome", got)
			}
			want := []string{test.outcome + "/" + test.state}
			if got := testutil.MerchantEndStates(t, f.db, "withdrawal", f.withdrawalID.String()); !slices.Equal(got, want) {
				t.Fatalf("a merchant applying the docs' rule ends at %v, want only %v", got, want)
			}
		})
	}
}
