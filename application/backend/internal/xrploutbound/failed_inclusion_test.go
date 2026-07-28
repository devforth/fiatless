package xrploutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// broadcastAccepted runs the lane to `broadcast`, which is where a tec-class
// result also arrives: node.go maps tec to SendAccepted deliberately, because
// tec CONSUMED THE SEQUENCE and nothing may re-sign against it. So the send that
// produces a failed inclusion is, correctly, an accepted one.
func (f *fixture) broadcastAccepted(t *testing.T) PreparedTransaction {
	t.Helper()
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, time.Second,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendAccepted, "rippled-1", nil
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	return prepared
}

// TestATecClassXRPLResultDoesNotPay is the money-path defect this lane shipped
// with.
//
// Settlement claimed on `transaction.succeeded IS NOT NULL`, which is TRUE for
// succeeded = FALSE. A tec result is validated into a ledger, burns the fee,
// consumes the sequence and moves no XRP — and it settled exactly as a
// tesSUCCESS did. The customer was debited the full principal for a payment that
// never arrived, and the withdrawal reached `confirmed`, which the lifecycle
// trigger makes terminal and immutable. Nothing downstream could undo it.
func TestATecClassXRPLResultDoesNotPay(t *testing.T) {
	f := newFixture(t)
	prepared := f.broadcastAccepted(t)
	f.observeOutcome(t, prepared.TxHash, prepared.FeeDrops, false)

	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle the failed XRPL withdrawal: %v", err)
	}

	// Terminal, and it says why. failure_retryable is FALSE because `failed` is
	// immutable — nothing may re-queue this row — and because the sequence this
	// payment consumed is gone: any further attempt is a new payment decision,
	// not a resumption of this one.
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawals
		 WHERE id = ? AND status = 'failed'
		   AND failure_code = 'protocol_execution_failed'
		   AND btrim(failure_message) <> '' AND failure_retryable = FALSE
		   AND completed_at IS NOT NULL AND tx_hash = ?
	`, f.withdrawalID, prepared.TxHash); got != "1" {
		t.Fatal("the failed payment did not end failed with a stated reason")
	}

	// The principal is the customer's again; the fee is really gone.
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND purpose = 'principal' AND status = 'released'
		   AND release_reason_code = 'protocol_execution_failed'
		   AND settlement_posting_id IS NULL
	`, f.withdrawalID); got != "1" {
		t.Fatal("the principal hold was not released back to the project")
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND purpose = 'network_fee' AND status = 'consumed'
	`, f.withdrawalID); got != "1" {
		t.Fatal("the fee hold did not reach a terminal state")
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, f.withdrawalID); got != "0" {
		t.Fatal("a hold stayed active, which permanently reduces spendable balance")
	}

	// NOTHING was posted against the principal. This is the whole defect.
	if got := f.scalar(t, `
		SELECT count(*)::text FROM project_asset_postings
		 WHERE withdrawal_id = ? AND role = 'principal'
	`, f.withdrawalID); got != "0" {
		t.Fatal("the customer was debited for a payment that delivered nothing")
	}
	postedFee, err := decimal.NewFromString(f.scalar(t, `
		SELECT amount::text FROM project_asset_postings
		 WHERE withdrawal_id = ? AND role = 'network_fee'
	`, f.withdrawalID))
	if err != nil {
		t.Fatalf("read the fee posting: %v", err)
	}
	if want := decimal.NewFromInt(prepared.FeeDrops).Shift(-xrpDecimals); !postedFee.Equal(want) {
		t.Fatalf("posted fee %s, want the fee actually burned %s", postedFee, want)
	}

	// The balance a project may now spend: seeded 1000 XRP, charged the fee only.
	spendable, err := decimal.NewFromString(f.scalar(t, `
		SELECT (COALESCE(SUM(CASE WHEN direction = 'credit' THEN amount ELSE -amount END), 0)
		      - COALESCE((
		          SELECT SUM(hold.amount) FROM withdrawal_reservations AS hold
		           WHERE hold.project_id = posting.project_id
		             AND hold.chain_asset_id = posting.chain_asset_id
		             AND hold.status = 'active'
		        ), 0))::text
		  FROM project_asset_postings AS posting
		 WHERE posting.project_id = ? AND posting.chain_asset_id = ?
		 GROUP BY posting.project_id, posting.chain_asset_id
	`, defaultProjectID, f.assetID))
	if err != nil {
		t.Fatalf("read the spendable balance: %v", err)
	}
	want := decimal.NewFromInt(1000).Sub(decimal.NewFromInt(prepared.FeeDrops).Shift(-xrpDecimals))
	if !spendable.Equal(want) {
		t.Fatalf("spendable balance %s, want %s — the 12.5 XRP that never left "+
			"must be spendable again", spendable, want)
	}

	// And the lane moves on. A row it can neither settle nor fail would be
	// claimed on every cycle forever, which is the shape a livelock takes here.
	if err := f.store.SettleNext(
		context.Background(), "settler-1"); !errors.Is(err, ErrNothingToSettle) {
		t.Fatalf("second settlement pass = %v, want ErrNothingToSettle", err)
	}
	// Nor does recovery take it: a tec transaction is ON the chain, so the
	// absence proof can never hold, and `failed` is not `broadcast` either.
	if err := f.store.Recover(context.Background(), "recovery-1",
		[]uuid.UUID{f.blockchainID}, time.Second); !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("recovery pass = %v, want ErrNothingToRecover", err)
	}
}

// TestASuccessfulXRPLPaymentStillSettlesUnchanged is the other half. The failure
// branch is only safe if it is a branch — a guard that also changes the
// successful path has replaced one money bug with another.
func TestASuccessfulXRPLPaymentStillSettlesUnchanged(t *testing.T) {
	f := newFixture(t)
	prepared := f.broadcastAccepted(t)
	f.observeOutcome(t, prepared.TxHash, prepared.FeeDrops, true)

	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle the successful XRPL withdrawal: %v", err)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawals
		 WHERE id = ? AND status = 'confirmed' AND failure_code IS NULL
	`, f.withdrawalID); got != "1" {
		t.Fatal("a successful payment no longer confirms")
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'consumed'
	`, f.withdrawalID); got != "2" {
		t.Fatal("a successful settlement must consume both holds, releasing neither")
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM project_asset_postings
		 WHERE withdrawal_id = ? AND role = 'principal' AND amount = 12.5
	`, f.withdrawalID); got != "1" {
		t.Fatal("a successful payment did not debit its principal")
	}

	// And the merchant is told, by the transition itself, what was paid. XRPL
	// wrote no withdrawal lifecycle event at all before migration 98: a
	// customer's payout landed and the only record was a status column.
	if got := f.scalar(t, `
		SELECT count(*)::text FROM outbox_events
		 WHERE aggregate_type = 'withdrawal' AND aggregate_id = ?::text
		   AND event_type = 'withdrawal.confirmed'
		   AND payload -> 'amounts' = jsonb_build_array(jsonb_build_object(
		           'chain_asset_id', ?::text, 'amount', '12.5'))
	`, f.withdrawalID, f.assetID); got != "1" {
		t.Fatal("the confirmed XRPL withdrawal announced nothing, or not what it paid")
	}
}
