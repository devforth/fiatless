package bitcoinoutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/withdrawalreaper"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The claim asks what spent a payout's coins of a signed payout alone, and once for all its versions: behind 2,000
// payouts that never signed it asks both answers of the one signed payout, whatever the queue's length.
func TestTheBitcoinClaimAsksTheSpenderOfSignedPayoutsAlone(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	for _, rate := range []int64{10, 40} {
		f.resendCycles(t, &stubNode{outcome: SendAmbiguous}, rate, 1)
	}
	if got := f.scalar(t, `SELECT count(*)::text FROM bitcoin_transaction_intents`); got != "2" {
		t.Fatalf("premise: the payout signed %s versions, want 2", got)
	}
	f.retryDue(t)
	asked := func(queued int) int64 {
		f.copies(t, queued, "")
		testutil.LiveStatistics(t, f.db)
		return testutil.FunctionCalls(t, f.db, "bitcoin_payout_coin_spender", func(tx *gorm.DB) {
			store, err := NewStore(tx)
			if err != nil {
				t.Fatal(err)
			}
			// Rolled back, so each queue is claimed from scratch.
			_ = tx.Transaction(func(*gorm.DB) error {
				if _, err := store.Claim(context.Background(), "plan-probe", []uuid.UUID{f.blockchainID},
					time.Minute); err != nil {
					t.Fatalf("the claim behind %d payouts = %v, want one", queued, err)
				}
				return errors.New("rolled back")
			})
		})
	}
	if short, long := asked(20), asked(2000); short != 2 || long != 2 {
		t.Fatalf("the claim asked the spender %d times behind 20 payouts and %d behind 2,020, want 2 each", short, long)
	}
}

// Another transaction spent a signed payout's coin: nothing claims the payout, a case names it, and once a reorg takes
// that transaction the lane sends the payout again by itself. Its case goes once the payout ended.
func TestABitcoinPayoutWhoseCoinWasSpentWaitsUntilAReorgTakesTheSpender(t *testing.T) {
	t.Parallel()
	for name, spender := range map[string]struct{ txid, payTo string }{
		"foreign":            {foreignSpend, "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"},
		"the payout by hand": {paidElsewhere, ""},
	} {
		t.Run(name, func(t *testing.T) { aSpentCoinHoldsThePayoutWhileItsSpenderStands(t, spender.txid, spender.payTo) })
	}
}

// An empty payTo pays exactly the payout.
func aSpentCoinHoldsThePayoutWhileItsSpenderStands(t *testing.T, spender, payTo string) {
	t.Parallel()
	f := newOutboundFixture(t)
	ctx := context.Background()
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	signed := f.signAndLoseTheAnswer(t)
	coins := []consolidationCoin{{outpoint: nonPalindromicTxID + ":0", address: f.treasury, sats: 900_000}}
	var spend uuid.UUID
	if payTo == "" {
		spend = f.paidBy(t, spender, coins, 399_000)
	} else {
		spend = f.confirmedSpend(t, spender, coins, []treasuryOutput{{address: payTo, sats: 899_000}})
	}
	state := func() string {
		t.Helper()
		return f.scalar(t, `
			SELECT withdrawal.status || '/' || withdrawal.attempt_count || ' case=' || parked.status || ':' ||
			       COALESCE(parked.resolution_code, parked.attention_reason_code)
			  FROM outbound_reconciliation_cases AS parked JOIN withdrawals AS withdrawal ON withdrawal.id = parked.withdrawal_id
			 WHERE withdrawal.id = ?`, f.withdrawalID)
	}
	node := &stubNode{outcome: SendAccepted}
	worker := f.worker(t, node, &stubFees{rate: 10})
	if _, err := f.store.Claim(ctx, "worker-2", []uuid.UUID{f.blockchainID}, time.Minute); !errors.Is(err, ErrNoWork) {
		t.Fatalf("a claim before the case is open = %v, want no work: the coin is gone", err)
	}
	for range 2 {
		if err := worker.ProcessNext(ctx); err != nil {
			t.Fatalf("a cycle over the spent coin: %v", err)
		}
	}
	if got := state(); got != "queued/1 case=operator_attention:"+codeSignedCoinsSpentElsewhere || node.calls != 0 {
		t.Fatalf("the payout is %s after %d sends, want it waiting unsent", got, node.calls)
	}

	if err := f.rewind(t, spend); err != nil {
		t.Fatalf("take the spender's block back: %v", err)
	}
	f.ingest(t)
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, f.withdrawalID)
	if err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("the cycle after the reorg: %v", err)
	}
	if got := state(); got != "broadcast/2 case=operator_attention:"+codeSignedCoinsSpentElsewhere || node.calls != 1 {
		t.Fatalf("after the reorg the payout is %s after %d sends, want it sent again", got, node.calls)
	}

	f.landPayoutVersion(t, signed.TxID)
	f.drainConfirmations(t)
	if err := worker.SettleNext(ctx); err != nil {
		t.Fatalf("settle the payout sent again: %v", err)
	}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		reaper, err := withdrawalreaper.NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		if cancelled, err := reaper.CancelEndedCases(ctx, 0); err != nil || cancelled != 1 {
			t.Fatalf("the reaper cancelled %d cases, %v; want the ended payout's", cancelled, err)
		}
	})
	if got := state(); got != "confirmed/2 case=cancelled:payout_ended" {
		t.Fatalf("at the end the payout is %s, want confirmed with its case gone", got)
	}
}
