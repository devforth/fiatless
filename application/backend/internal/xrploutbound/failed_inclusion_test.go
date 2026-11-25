package xrploutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// A tec result is an accepted send: it consumed the sequence, so nothing may re-sign against it.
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

func TestATecClassXRPLResultDoesNotPay(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	prepared := f.broadcastAccepted(t)
	f.observeOutcome(t, prepared.TxHash, prepared.FeeDrops, false)

	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle the failed XRPL withdrawal: %v", err)
	}

	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawals
		 WHERE id = ? AND status = 'failed'
		   AND failure_code = 'protocol_execution_failed'
		   AND btrim(failure_message) <> '' AND failure_retryable = FALSE
		   AND completed_at IS NOT NULL AND tx_hash = ?
	`, f.withdrawalID, prepared.TxHash); got != "1" {
		t.Fatal("the failed payment did not end failed with a stated reason")
	}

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

	// The balance now spendable: seeded 1000 XRP, charged the fee only.
	spendable, err := decimal.NewFromString(f.scalar(t, `
		SELECT (COALESCE(SUM(CASE WHEN direction = 'credit' THEN amount ELSE -amount END), 0)
		      - COALESCE((
		          SELECT SUM(hold.amount) FROM withdrawal_reservations AS hold
		           WHERE hold.project_asset_account_id = posting.project_asset_account_id
		             AND hold.status = 'active'
		        ), 0))::text
		  FROM project_asset_postings AS posting
		 WHERE posting.chain_asset_id = ?
		 GROUP BY posting.project_asset_account_id
	`, f.assetID))
	if err != nil {
		t.Fatalf("read the spendable balance: %v", err)
	}
	want := decimal.NewFromInt(1000).Sub(decimal.NewFromInt(prepared.FeeDrops).Shift(-xrpDecimals))
	if !spendable.Equal(want) {
		t.Fatalf("spendable balance %s, want %s — the 12.5 XRP that never left "+
			"must be spendable again", spendable, want)
	}

	if err := f.store.SettleNext(
		context.Background(), "settler-1"); !errors.Is(err, ErrNothingToSettle) {
		t.Fatalf("second settlement pass = %v, want ErrNothingToSettle", err)
	}
	if err := f.store.Recover(context.Background(), "recovery-1",
		[]uuid.UUID{f.blockchainID}, time.Second, untouchedTreasury); !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("recovery pass = %v, want ErrNothingToRecover", err)
	}
}

func TestASuccessfulXRPLPaymentStillSettlesUnchanged(t *testing.T) {
	t.Parallel()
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

	if got := f.scalar(t, `
		SELECT count(*)::text FROM outbox_events
		 WHERE aggregate_type = 'withdrawal' AND aggregate_id = ?::text
		   AND event_type = 'withdrawal.confirmed'
		   AND payload -> 'amounts' = jsonb_build_array(jsonb_build_object(
		           'asset_id', ?::text, 'amount', '12.5'))
	`, f.withdrawalID, f.assetID); got != "1" {
		t.Fatal("the confirmed XRPL withdrawal announced nothing, or not what it paid")
	}
}
