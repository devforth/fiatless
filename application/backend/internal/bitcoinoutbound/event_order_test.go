package bitcoinoutbound

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A block holds the payout's transaction short of its depth: it says confirming then and confirmed only at the depth,
// from a later pass; a merchant applying the docs' rule still ends at confirmed.
func TestABitcoinPayoutSaysConfirmingFromItsInclusionAndConfirmedAtTheDepth(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	prepared, err := f.store.PrepareSignedTransaction(context.Background(), f.claim(t).Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, time.Minute,
		func(context.Context, []byte) (SendOutcome, string, error) { return SendAccepted, "node-1", nil }); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	spent := []string{nonPalindromicTxID + ":0"}
	f.recordSpend(t, prepared.TxID, spent)
	f.setDepth(t, prepared.TxID, "detected")
	f.passAsRuntime(t)

	events := `SELECT COALESCE(string_agg(event_type, ',' ORDER BY created_at), '') FROM outbox_events
		WHERE aggregate_id = ?::text AND event_type IN ('payout.confirming', 'payout.confirmed')`
	linked := `SELECT withdrawal.status || ' ' || (withdrawal.chain_transaction_id = landed.id)
		  FROM withdrawals AS withdrawal JOIN chain_transactions AS landed ON landed.tx_hash = withdrawal.tx_hash
		 WHERE withdrawal.id = ?`
	if got := f.scalar(t, linked, f.withdrawalID); got != "confirming true" {
		t.Fatalf("in a block short of its depth the payout is %q, want confirming on its transaction", got)
	}
	if got := f.scalar(t, events, f.withdrawalID); got != "payout.confirming" {
		t.Fatalf("in a block short of its depth the payout announced %q, want payout.confirming alone", got)
	}

	// Its coins were taken as spent at the depth, and a reorg put it back in a newer block, one short of a depth of two:
	// not settled, nor counted as refused.
	f.setDepth(t, prepared.TxID, "confirmed")
	f.ingest(t)
	policy := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO confirmation_policies (id, blockchain_id, version, required_confirmation_count, created_by,
		       change_reason, activated_at)
		SELECT ?, blockchain_id, version + 1, 2, 'event-order-test', 'a depth of two', now()
		  FROM confirmation_policies WHERE blockchain_id = ?`, policy, f.blockchainID)
	mustExec(t, f.db, `
		UPDATE chain_transactions AS landed
		   SET state = 'confirming', effective_policy_id = policy.id, effective_policy_version = policy.version,
		       required_confirmation_count = 2, current_confirmation_count = 1, remaining_confirmation_count = 1,
		       progress_percent = 50, confirmed_at = NULL
		  FROM confirmation_policies AS policy WHERE policy.id = ? AND landed.tx_hash = ?`, policy, prepared.TxID)
	f.passAsRuntime(t)
	if got := f.scalar(t, `SELECT status || ' ' || COALESCE(last_error, '-') FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "confirming -" {
		t.Fatalf("one block short of its depth the payout is %q, want confirming and no refusal", got)
	}

	f.setDepth(t, prepared.TxID, "confirmed")
	f.settleAsRuntime(t)
	if got := f.scalar(t, events, f.withdrawalID); got != "payout.confirming,payout.confirmed" {
		t.Fatalf("at the depth the payout announced %s, want confirming and then confirmed", got)
	}
	want := []string{"payout.confirmed/confirmed"}
	if got := testutil.MerchantEndStates(t, f.db, "withdrawal", f.withdrawalID.String()); !slices.Equal(got, want) {
		t.Fatalf("a merchant applying the docs' rule ends at %v, want only %v", got, want)
	}
}

// Settlement's pass while nothing is deep enough: it only links or unlinks what a block holds.
func (f *outboundFixture) passAsRuntime(t *testing.T) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SettleNext(context.Background(), "settler-1"); !errors.Is(err, ErrNothingToSettle) {
			t.Fatalf("settle short of the depth: %v, want nothing to settle", err)
		}
	})
}

// The live scanner's reading short of the depth, or the confirmation worker's at it.
func (f *outboundFixture) setDepth(t *testing.T, txHash, state string) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = ?, confirmed_at = CASE WHEN ? = 'confirmed' THEN now() END,
		       current_confirmation_count = CASE WHEN ? = 'confirmed' THEN required_confirmation_count ELSE 0 END,
		       remaining_confirmation_count = CASE WHEN ? = 'confirmed' THEN 0 ELSE required_confirmation_count END,
		       progress_percent = CASE WHEN ? = 'confirmed' THEN 100 ELSE 0 END
		 WHERE blockchain_id = ? AND tx_hash = ?`, state, state, state, state, state, f.blockchainID, txHash)
}

// A reorg takes the block of the version the payout said confirming on: it returns to broadcast, unlinked, with its holds,
// a payout with its own coin still goes out, and it settles once, by the version that lands.
func TestABitcoinPayoutAReorgTookAfterItsInclusionSettlesByTheVersionThatLands(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	first, second := f.twoVersions(t)

	included := f.detectedIn(t, 20, second.TxID)
	f.passAsRuntime(t)
	if got, want := f.reorgState(t), "confirming tx="+second.TxID+" off_chain=false account=active"; got != want {
		t.Fatalf("in a block the payout is %q, want %q", got, want)
	}
	if err := f.rewind(t, included); err != nil {
		t.Fatalf("revert the included version: %v", err)
	}
	f.passAsRuntime(t)
	if got, want := f.reorgState(t), "broadcast tx="+second.TxID+" off_chain=false account=active"; got != want ||
		f.scalar(t, `SELECT (chain_transaction_id IS NULL)::text FROM withdrawals WHERE id = ?`, f.withdrawalID) != "true" {
		t.Fatalf("after the reorg the payout is %q, want %q and unlinked", got, want)
	}

	f.fund(t, nonPalindromicTxID, 1, 400_000)
	next := f.seedWithdrawal(t, "0.001")
	f.asRuntime(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}, func(worker *Worker) { f.cycles(t, worker, 1) })
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`, next); got != "broadcast/1" {
		t.Fatalf("a payout beside the reorged one is %s, want it sent", got)
	}

	f.observeSpend(t, first.TxID, []string{nonPalindromicTxID + ":0"})
	f.settleAsRuntime(t)
	if got, want := f.reorgState(t), "confirmed tx="+first.TxID+" off_chain=false account=active"; got != want {
		t.Fatalf("after the other version settled the payout is %q, want %q", got, want)
	}
	if got := f.scalar(t, `SELECT count(*)::text FROM ledger_postings WHERE withdrawal_id = ?`, f.withdrawalID); got != "2" {
		t.Fatalf("the payout posted %s times, want its amount and its fee once", got)
	}
}
