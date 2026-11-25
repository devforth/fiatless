package bitcoinoutbound

import (
	"testing"
)

// A payout below its destination's dust limit, queued before the API refused one, fails by name at its first claim;
// the next payout is paid.
func TestADustBitcoinPayoutFailsByNameAtItsFirstClaim(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	next := f.withdrawalID
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() + interval '1 hour' WHERE id = ?`, next)
	// 100 sat to a taproot address, whose dust limit is 330.
	dust := f.seedWithdrawal(t, "0.000001")
	node := &stubNode{outcome: SendAccepted}
	f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) {
		f.cycles(t, worker, 1)
		mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, next)
		f.cycles(t, worker, 1)
	})
	if got := f.scalar(t, `
		SELECT status || '/' || failure_code || '/attempts=' || attempt_count || '/' ||
		       (SELECT count(*) FROM bitcoin_utxo_reservations WHERE withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE id = ?`, dust); got != "failed/"+CodeAmountBelowDustLimit+"/attempts=1/0" {
		t.Fatalf("the dust payout is %s, want failed/%s/attempts=1/0", got, CodeAmountBelowDustLimit)
	}
	if f.refused(t) {
		t.Fatal("a dust payout marked the asset unpayable; the treasury can pay every other payout")
	}
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		next); got != "broadcast/1" || node.calls != 1 {
		t.Fatalf("the next payout is %s after %d send(s), want broadcast/1 after one", got, node.calls)
	}
}
