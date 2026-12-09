package bitcoinoutbound

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Signet's estimate of 1,999 sat/vB against a 500 ceiling held payouts that read waiting_reason null: each now names
// the wait, the lane does not fail for a wait that ends by itself, and the name goes once the estimate fits.
func TestAPayoutHeldByTheFeeCeilingNamesItAndGoesOnceItFits(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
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

// Round 30 merge [8]: the ceiling's name overwrote a scheduled retry's reason and its clearing left none, so the payout
// read waiting_reason null after the episode. The ceiling now names only a payout that names nothing else.
func TestARetryScheduledPayoutKeepsItsReasonThroughAFeeCeilingEpisode(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	retried := f.seedWithdrawal(t, "0.005")
	mustExec(t, f.db, `UPDATE withdrawals SET last_error = ?, last_error_at = now(),
		next_attempt_at = now() + interval '1 hour' WHERE id = ?`, codeNodeRejected, retried)
	waiting := func() string {
		var reasons []string
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			api, err := repositories.NewSQLExternalAPIStore(runtime, []uuid.UUID{f.blockchainID},
				nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []uuid.UUID{retried, f.withdrawalID} {
				shown, err := api.GetWithdrawal(context.Background(), id)
				if err != nil {
					t.Fatal(err)
				}
				reason := "-"
				if shown.WaitingReason != nil {
					reason = string(*shown.WaitingReason)
				}
				reasons = append(reasons, reason)
			}
		})
		return strings.Join(reasons, ",")
	}
	fees := &stubFees{err: fmt.Errorf("%w: node estimated 1999 sat/vB, ceiling is 500", bitcoinutxo.ErrFeeRateOutOfPolicy)}
	f.asRuntime(t, &stubNode{outcome: SendAccepted}, fees, func(worker *Worker) {
		f.cycles(t, worker, 2)
		if got := waiting(); got != "retry_scheduled,network_unavailable" {
			t.Fatalf("over the ceiling the retried and the fresh payout wait as %s, want retry_scheduled,network_unavailable",
				got)
		}
		fees.err, fees.rate = nil, 10
		f.cycles(t, worker, 1)
	})
	if got := waiting(); got != "retry_scheduled,-" ||
		f.scalar(t, `SELECT last_error FROM withdrawals WHERE id = ?`, retried) != codeNodeRejected {
		t.Fatalf("once fees fit the payouts wait as %s, want the retry still scheduled and the fresh one sent", got)
	}
}

// The consolidation reads the same estimate: over the ceiling it waits unsigned, and the lane does not fail.
func TestAConsolidationHeldByTheFeeCeilingWaitsWithoutFailingTheLane(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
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
