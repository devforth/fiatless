package tronoutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func TestAnIncludedButFailedTronTransactionDoesNotPay(t *testing.T) {
	t.Parallel()
	fixture := newAdoptionFixture(t)
	prepared := fixture.signAmbiguously(t, time.Minute)

	const feeSun = int64(420_000)
	fixture.observeOutcome(t, prepared.TxHash, feeSun, false)
	if _, err := fixture.store.AdoptLandedTransaction(
		context.Background(), fixture.networks()); err != nil {
		t.Fatalf("adopt the landed Tron transaction: %v", err)
	}
	if err := fixture.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle the failed Tron withdrawal: %v", err)
	}

	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawals
		 WHERE id = ? AND status = 'failed'
		   AND failure_code = 'protocol_execution_failed'
		   AND btrim(failure_message) <> '' AND failure_retryable = FALSE
		   AND completed_at IS NOT NULL AND tx_hash = ?
	`, fixture.withdrawalID, prepared.TxHash); got != 1 {
		t.Fatal("the failed transfer did not end failed with a stated reason")
	}

	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND purpose = 'principal' AND status = 'released'
		   AND release_reason_code = 'protocol_execution_failed'
		   AND settlement_posting_id IS NULL
	`, fixture.withdrawalID); got != 1 {
		t.Fatal("the principal hold was not released back to the project")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND purpose = 'network_fee' AND status = 'consumed'
	`, fixture.withdrawalID); got != 1 {
		t.Fatal("the fee hold did not reach a terminal state")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, fixture.withdrawalID); got != 0 {
		t.Fatal("a hold stayed active, which permanently reduces spendable balance")
	}

	if got := fixture.scalar(t, `
		SELECT count(*) FROM project_asset_postings
		 WHERE withdrawal_id = ? AND role = 'principal'
	`, fixture.withdrawalID); got != 0 {
		t.Fatal("the customer was debited for a transfer that delivered nothing")
	}
	var postedFee decimal.Decimal
	if err := fixture.db.Raw(`
		SELECT amount FROM project_asset_postings
		 WHERE withdrawal_id = ? AND role = 'network_fee'
	`, fixture.withdrawalID).Row().Scan(&postedFee); err != nil {
		t.Fatalf("read the fee posting: %v", err)
	}
	if want := decimal.NewFromInt(feeSun).Shift(-6); !postedFee.Equal(want) {
		t.Fatalf("posted fee %s, want the fee actually burned %s", postedFee, want)
	}

	// Seeded 100 TRX, charged the fee only; keyed by account, as the database does.
	var spendable decimal.Decimal
	if err := fixture.db.Raw(`
		SELECT COALESCE(SUM(CASE WHEN direction = 'credit' THEN amount ELSE -amount END), 0)
		     - COALESCE((
		         SELECT SUM(hold.amount) FROM withdrawal_reservations AS hold
		          WHERE hold.project_asset_account_id = posting.project_asset_account_id
		            AND hold.chain_asset_id = posting.chain_asset_id
		            AND hold.status = 'active'
		       ), 0)
		  FROM project_asset_postings AS posting
		 WHERE posting.chain_asset_id = ?
		 GROUP BY posting.project_asset_account_id, posting.chain_asset_id
	`, fixture.assetID).Row().Scan(&spendable); err != nil {
		t.Fatalf("read the spendable balance: %v", err)
	}
	if want := decimal.NewFromInt(100).Sub(decimal.NewFromInt(feeSun).Shift(-6)); !spendable.Equal(want) {
		t.Fatalf("spendable balance %s, want %s — the 2.5 TRX that never left "+
			"must be spendable again", spendable, want)
	}

	if err := fixture.store.SettleNext(
		context.Background(), "settler-1"); !errors.Is(err, ErrNothingToSettle) {
		t.Fatalf("second settlement pass = %v, want ErrNothingToSettle", err)
	}
}

func TestASuccessfulTronTransactionStillSettlesUnchanged(t *testing.T) {
	t.Parallel()
	fixture := newAdoptionFixture(t)
	prepared := fixture.signAmbiguously(t, time.Minute)

	const feeSun = int64(420_000)
	fixture.observeOutcome(t, prepared.TxHash, feeSun, true)
	if _, err := fixture.store.AdoptLandedTransaction(
		context.Background(), fixture.networks()); err != nil {
		t.Fatalf("adopt the landed Tron transaction: %v", err)
	}
	if err := fixture.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle the successful Tron withdrawal: %v", err)
	}

	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawals
		 WHERE id = ? AND status = 'confirmed' AND failure_code IS NULL
	`, fixture.withdrawalID); got != 1 {
		t.Fatal("a successful transfer no longer confirms")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'consumed'
	`, fixture.withdrawalID); got != 2 {
		t.Fatal("a successful settlement must consume both holds, releasing neither")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM project_asset_postings
		 WHERE withdrawal_id = ? AND role = 'principal' AND amount = 2.5
	`, fixture.withdrawalID); got != 1 {
		t.Fatal("a successful transfer did not debit its principal")
	}

	if got := fixture.scalar(t, `
		SELECT count(*) FROM outbox_events
		 WHERE aggregate_type = 'withdrawal' AND aggregate_id = ?::text
		   AND event_type = 'withdrawal.confirmed'
		   AND payload -> 'amounts' = jsonb_build_array(jsonb_build_object(
		           'asset_id', ?::text, 'amount', '2.5'))
	`, fixture.withdrawalID, fixture.assetID); got != 1 {
		t.Fatal("the confirmed Tron withdrawal announced nothing, or not what it paid")
	}
}
