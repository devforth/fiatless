package solanaoutbound

import (
	"context"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A person's transfer is found to have paid the payout between its claim and its signature: it is not signed, spends one
// attempt and waits for a person, and the payout behind it goes out.
func TestASolanaPayoutPaidAfterItsClaimIsNotSignedAndTheNextOneGoes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	opstest.PaidByHandAtItsClaim(t, f.db, f.withdrawalID, strings.Repeat("5Kd3", 22), 9, testFee)
	next := f.seedWithdrawalOf(t, f.assetID, destinationPubkey, "1", f.destinationType())
	node := &treasuryNode{treasury: fundedTreasury}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := range 4 {
			err := worker.ProcessNext(context.Background())
			if cycle == 0 {
				testutil.RequireRefusal(t, err, "55000", "payout_repeats_outflow", "sign the paid payout")
			} else if err != nil {
				t.Fatalf("cycle %d: %v", cycle, err)
			}
			mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, f.withdrawalID)
		}
	})
	opstest.RequireWaitsForAPerson(t, f.db, f.withdrawalID, "queued/1/signing_failed/0/0")
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, next); got != "broadcast" || node.sent != 1 {
		t.Fatalf("the payout behind it is %s after %d sends, want it broadcast by the one send", got, node.sent)
	}
}
