package bitcoinoutbound

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"fiatless/internal/bitcoinutxo"
	"fiatless/internal/outbound"
)

// Signet's estimate of 1,999 sat/vB against a 500 ceiling held payouts that read waiting_reason null: each now names
// the wait, the lane does not fail for a wait that ends by itself, and the name goes once the estimate fits.
func TestAPayoutHeldByTheFeeCeilingNamesItAndGoesOnceItFits(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	underfunded := f.seedWithdrawal(t, "50")
	mustExec(t, f.db, `UPDATE withdrawals SET last_error = 'treasury_funds_insufficient', last_error_at = now()
	                    WHERE id = ?`, underfunded)
	fees := &stubFees{err: fmt.Errorf("%w: node estimated 1999 sat/vB, ceiling is 500", bitcoinutxo.ErrFeeRateOutOfPolicy)}
	f.asRuntime(t, &stubNode{outcome: SendAccepted}, fees, func(worker *Worker) {
		f.cycles(t, worker, 3)
		if got := f.outcome(t); got != "queued/0/-/"+outbound.FeeAboveLimitCode+"/0/0/0" {
			t.Fatalf("outcome over the ceiling = %s, want it queued, unclaimed and named", got)
		}
		if got := f.scalar(t, `SELECT last_error FROM withdrawals WHERE id = ?`, underfunded); got !=
			string(CodeTreasuryFundsInsufficient) {
			t.Fatalf("a payout waiting on the treasury now reads %s", got)
		}
		fees.err, fees.rate = nil, 10
		f.cycles(t, worker, 1)
	})
	if got := f.outcome(t); got != "broadcast/1/-/-/2/1/1" {
		t.Fatalf("outcome once the estimate fits = %s, want broadcast/1/-/-/2/1/1", got)
	}
	if got := f.scalar(t, `SELECT count(*) FROM withdrawals WHERE last_error = ?`, outbound.FeeAboveLimitCode); got != "0" {
		t.Fatalf("%s payouts still name the fee ceiling", got)
	}
}

// The consolidation reads the same estimate: over the ceiling it waits unsigned, and the lane does not fail.
func TestAConsolidationHeldByTheFeeCeilingWaitsWithoutFailingTheLane(t *testing.T) {
	f := newOutboundFixture(t)
	f.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)
	node := &scriptedNode{outcome: SendAccepted}
	fees := &stubFees{err: fmt.Errorf("%w: node estimated 1999 sat/vB, ceiling is 500", bitcoinutxo.ErrFeeRateOutOfPolicy)}
	worker := f.sweepWorkerOn(t, f.store, node, fees)
	if err := worker.OpenSweep(context.Background(), f.sweepNetwork(), f.sweepSettings()); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	for cycle := 0; cycle < 3; cycle++ {
		if err := worker.SweepNext(context.Background(), f.sweepSettings()); err != nil {
			t.Fatalf("cycle %d over the ceiling = %v, want a wait", cycle, err)
		}
		mustExec(t, f.db, `UPDATE bitcoin_sweep_runs SET next_attempt_at = clock_timestamp() WHERE blockchain_id = ?`,
			f.blockchainID)
	}
	if len(node.wires) != 0 || f.scalar(t, `SELECT count(*) FROM bitcoin_sweep_intents`) != "0" {
		t.Fatalf("over the ceiling the consolidation signed or sent: %d sends", len(node.wires))
	}
	fees.err, fees.rate = nil, 10
	if err := worker.SweepNext(context.Background(), f.sweepSettings()); err != nil || len(node.wires) != 1 {
		t.Fatalf("once the estimate fits = %v after %d sends, want one", err, len(node.wires))
	}
}
