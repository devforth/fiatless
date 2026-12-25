package solanaoutbound

import (
	"errors"
	"slices"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const (
	payoutEvents = `SELECT COALESCE(string_agg(event_type, ',' ORDER BY created_at), '') FROM outbox_events
		WHERE aggregate_id = ?::text AND event_type IN ('payout.confirming', 'payout.confirmed', 'payout.failed')`
	payoutLink = `SELECT w.status || ' ' || COALESCE((w.chain_transaction_id = landed.id)::text, 'unlinked')
		  FROM withdrawals AS w LEFT JOIN chain_transactions AS landed ON landed.tx_hash = w.tx_hash
		 WHERE w.id = ?`
)

// A block holds the payout's transaction short of its depth: it says confirming then, on its transaction with both
// holds, and its outcome only at the depth, from a later pass; a merchant applying the docs' rule still ends there.
func TestASolanaPayoutSaysConfirmingFromItsInclusionAndItsOutcomeAtTheDepth(t *testing.T) {
	for _, test := range []struct {
		succeeded      bool
		outcome, state string
	}{{true, "payout.confirmed", "confirmed"}, {false, "payout.failed", "failed"}} {
		t.Run(test.outcome, func(t *testing.T) {
			f := newFixture(t)
			prepared := f.accepted(t, 100_000, 100_100)
			f.observeVerdict(t, prepared.TxHash, prepared.FeeLamports, test.succeeded, test.succeeded)
			f.setDepth(t, prepared.TxHash, "detected")
			f.passAsRuntime(t)
			if got := f.scalar(t, payoutLink, f.withdrawalID); got != "confirming true" || f.activeHolds(t) != "2" {
				t.Fatalf("in a block short of its depth the payout is %q with %s holds, want confirming on its "+
					"transaction with both holds", got, f.activeHolds(t))
			}
			if got := f.scalar(t, payoutEvents, f.withdrawalID); got != "payout.confirming" {
				t.Fatalf("in a block short of its depth the payout announced %q, want payout.confirming alone", got)
			}

			f.setDepth(t, prepared.TxHash, "confirmed")
			if err := f.settleAsRuntime(t); err != nil {
				t.Fatalf("settle at the depth: %v", err)
			}
			if got := f.scalar(t, payoutEvents, f.withdrawalID); got != "payout.confirming,"+test.outcome {
				t.Fatalf("at the depth the payout announced %s, want confirming and then %s", got, test.outcome)
			}
			want := []string{test.outcome + "/" + test.state}
			if got := testutil.MerchantEndStates(t, f.db, "withdrawal", f.withdrawalID.String()); !slices.Equal(got, want) {
				t.Fatalf("a merchant applying the docs' rule ends at %v, want only %v", got, want)
			}
		})
	}
}

// A reorg takes the block of a payout that said confirming: the next pass returns it to broadcast, unlinked, with both
// holds, and once its blockhash ages out the absence proof requeues it to be sent again.
func TestASolanaPayoutAReorgTookAfterItsInclusionWaitsAsBroadcastAndIsSentAgain(t *testing.T) {
	f := newFixture(t)
	prepared := f.accepted(t, 100_000, 100_100)
	f.observeInclusion(t, prepared.TxHash, prepared.FeeLamports)
	f.setDepth(t, prepared.TxHash, "detected")
	f.passAsRuntime(t)
	if got := f.scalar(t, payoutLink, f.withdrawalID); got != "confirming true" {
		t.Fatalf("in a block the payout is %q, want confirming on its transaction", got)
	}

	f.reorgOut(t, prepared.TxHash)
	f.passAsRuntime(t)
	if got := f.scalar(t, `SELECT status || ' ' || (chain_transaction_id IS NULL) FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast true" || f.activeHolds(t) != "2" {
		t.Fatalf("after the reorg the payout is %q with %s holds, want broadcast, unlinked, with both holds",
			got, f.activeHolds(t))
	}

	f.recordIngestedHeight(t, pastExpiry)
	if err := f.recoverAsRuntime(t, pastExpiry); err != nil {
		t.Fatalf("recover the reorged-out payout: %v", err)
	}
	if got := f.status(t) + " holds=" + f.activeHolds(t); got != "queued holds=0" {
		t.Fatalf("after its blockhash aged out the payout is %s, want requeued to be sent again", got)
	}
}

// While a reorg holds a confirming payout off the chain and its bytes can still land, another payout of the asset goes
// out; once the first lands again it settles once.
func TestASolanaPayoutAReorgTookSettlesOnceWhenItLandsAgain(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	prepared := f.accepted(t, 100_000, 100_100)
	f.observeInclusion(t, prepared.TxHash, prepared.FeeLamports)
	f.setDepth(t, prepared.TxHash, "detected")
	f.passAsRuntime(t)
	f.reorgOut(t, prepared.TxHash)
	f.passAsRuntime(t)

	reorged := f.withdrawalID
	f.withdrawalID = f.seedWithdrawal(t, f.assetID, f.scalar(t, `SELECT destination_address FROM withdrawals WHERE id = ?`, reorged))
	f.accepted(t, 100_000, 100_100)
	f.withdrawalID = reorged
	if got := f.status(t) + " holds=" + f.activeHolds(t); got != "broadcast holds=2" {
		t.Fatalf("beside another payout the reorged one is %s, want waiting with its holds", got)
	}

	testutil.LandAgain(t, f.db, prepared.TxHash)
	if err := f.settleAsRuntime(t); err != nil {
		t.Fatalf("settle the payout that landed again: %v", err)
	}
	f.passAsRuntime(t)
	if got := f.scalar(t, `SELECT status || ' postings=' || (SELECT count(*) FROM ledger_postings WHERE withdrawal_id = w.id)
		FROM withdrawals AS w WHERE id = ?`, reorged); got != "confirmed postings=2" {
		t.Fatalf("the payout that landed again is %q, want its amount and its fee charged once", got)
	}
}

// Settlement's pass while nothing is deep enough: it only links or unlinks what a block holds.
func (f *fixture) passAsRuntime(t *testing.T) {
	t.Helper()
	if err := f.settleAsRuntime(t); !errors.Is(err, ErrStillLive) {
		t.Fatalf("settle short of the depth: %v, want nothing to settle", err)
	}
}

// The live scanner's reading short of the depth, or the confirmation worker's at it.
func (f *fixture) setDepth(t *testing.T, txHash, state string) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = ?, confirmed_at = CASE WHEN ? = 'confirmed' THEN now() END,
		       current_confirmation_count = CASE WHEN ? = 'confirmed' THEN required_confirmation_count ELSE 0 END,
		       remaining_confirmation_count = CASE WHEN ? = 'confirmed' THEN 0 ELSE required_confirmation_count END,
		       progress_percent = CASE WHEN ? = 'confirmed' THEN 100 ELSE 0 END
		 WHERE blockchain_id = ? AND tx_hash = ?`, state, state, state, state, state, f.blockchainID, txHash)
}
