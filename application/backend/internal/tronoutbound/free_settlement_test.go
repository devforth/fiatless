package tronoutbound

import (
	"context"
	"testing"
	"time"
)

// Staked bandwidth makes a transfer free: nothing is charged, so no fee posts and the fee hold is released.
func TestAFreeTronWithdrawalSettles(t *testing.T) {
	t.Parallel()
	fixture := newAdoptionFixture(t)
	prepared := fixture.signAmbiguously(t, time.Minute)
	fixture.observeOutcome(t, prepared.TxHash, 0, true)
	if _, err := fixture.store.AdoptLandedTransaction(
		context.Background(), fixture.networks()); err != nil {
		t.Fatalf("adopt the landed Tron transaction: %v", err)
	}
	if err := fixture.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle the free Tron withdrawal: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawals
		 WHERE id = ? AND status = 'confirmed' AND failure_code IS NULL
	`, fixture.withdrawalID); got != 1 {
		t.Fatal("a free transfer does not confirm")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'consumed' AND purpose = 'principal'
	`, fixture.withdrawalID); got != 1 {
		t.Fatal("the principal hold was not consumed")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'released' AND purpose = 'network_fee'
		   AND release_reason_code = 'fee_not_charged'
	`, fixture.withdrawalID); got != 1 {
		t.Fatal("the fee hold was not released as not charged")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM project_asset_postings
		 WHERE withdrawal_id = ? AND role = 'network_fee'
	`, fixture.withdrawalID); got != 0 {
		t.Fatal("a free transfer posted a network fee")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM project_asset_postings
		 WHERE withdrawal_id = ? AND role = 'principal' AND amount = 2.5
	`, fixture.withdrawalID); got != 1 {
		t.Fatal("a free transfer did not debit its principal")
	}
}
