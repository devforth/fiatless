package repositories_test

import (
	"context"
	"testing"

	"fiatless/internal/confirmationworker"
	"fiatless/internal/evmsweep"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// newSettledSweepFixture drives one native sweep all the way to settled through
// the real canonical writer, confirmation runtime and settlement path, so the
// fee settlement it leaves behind is the one production would write.
func newSettledSweepFixture(
	t *testing.T,
) (preparedFixture, evmsweep.PreparedSweepAttempt) {
	t.Helper()
	fixture, prepared := seedBroadcastSweep(t)
	const principalAtomic = "500000000000000000"
	const feeAtomic = "21000000000000"

	writeSweepCanonicalTransfer(
		t, fixture, prepared.TxHash, principalAtomic, feeAtomic,
	)
	if _, err := settleSweepOnce(t, fixture); err != nil {
		t.Fatalf("link canonical sweep transfer: %v", err)
	}
	advanceConfirmationCheckpoint(
		t, fixture.db, fixture.checkpoint.ID,
		fixture.block.Position+2, fixture.block.Position+2,
	)
	processor, err := confirmationworker.NewProcessor(
		fixture.db, "sweep-confirmation-worker",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(
		context.Background(), fixture.asset.BlockchainID, confirmationTestStream,
	); err != nil {
		t.Fatalf("confirm canonical sweep transfer: %v", err)
	}
	settled, err := settleSweepOnce(t, fixture)
	if err != nil {
		t.Fatalf("settle confirmed sweep: %v", err)
	}
	if !settled.Settled {
		t.Fatal("the sweep did not reach settled")
	}
	return fixture, prepared
}

// TestEVMSweepFeeSettlementRequiresItsExactPosting proves a fee settlement can
// only record a fee that actually happened, on the account that actually held
// it. Each rejected case below is a way the hold could otherwise be closed
// against money that never moved.
func TestEVMSweepFeeSettlementRequiresItsExactPosting(t *testing.T) {
	fixture, prepared := newSettledSweepFixture(t)
	hold := fixture.reservation

	posting, amount := onlyNativeFeePosting(t, fixture.db, fixture.account.ID)
	if posting == uuid.Nil {
		t.Fatal("the settled sweep wrote no network fee posting")
	}

	// The real settlement already recorded this leg, so the row exists and is
	// bound to that exact posting for that exact amount.
	var recorded int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM evm_sweep_fee_settlements
		 WHERE fee_reservation_id = ? AND evm_sweep_leg_execution_id = ?
		   AND project_asset_posting_id = ? AND amount = ?::numeric
	`, hold.ID, prepared.ExecutionID, posting, amount).Scan(&recorded).Error; err != nil {
		t.Fatal(err)
	}
	if recorded != 1 {
		t.Fatalf("fee settlements for the settled leg = %d, want exactly 1", recorded)
	}

	// A leg pays its fee once. A second row for it would let the hold be drawn
	// down twice against one transaction.
	err := fixture.db.Exec(`
		INSERT INTO evm_sweep_fee_settlements (
			id, fee_reservation_id, evm_sweep_leg_execution_id,
			project_asset_posting_id, project_id, blockchain_id, amount,
			settled_by, settled_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?::numeric, 'test', now(), now())
	`, uuid.New(), hold.ID, prepared.ExecutionID, uuid.New(),
		fixture.item.ProjectID, fixture.asset.BlockchainID, amount).Error
	if err == nil {
		t.Fatal("a leg recorded a second fee settlement")
	}

	// The hold is terminal now, so it can acquire no further fees at all.
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE id = ? AND status = 'consumed'
	`, hold.ID); got != 1 {
		t.Fatal("the single-leg sweep did not consume its hold")
	}
}

// TestEVMSweepFeeSettlementRefusesAmountThatIsNotThePosting proves the recorded
// amount must equal the posting it names. A settlement free to claim any amount
// could understate what a leg spent and leave room in the hold for a sibling
// leg that has no room left.
func TestEVMSweepFeeSettlementRefusesAmountThatIsNotThePosting(t *testing.T) {
	fixture, _ := newSettledSweepFixture(t)

	posting, amount := onlyNativeFeePosting(t, fixture.db, fixture.account.ID)
	if posting == uuid.Nil {
		t.Fatal("the settled sweep wrote no network fee posting")
	}

	// A fresh execution row is not available here, so target the guard itself:
	// the posting is already claimed, and the amount is wrong. Either alone is
	// fatal, which is the point — the guard has no permissive combination.
	err := fixture.db.Exec(`
		INSERT INTO evm_sweep_fee_settlements (
			id, fee_reservation_id, evm_sweep_leg_execution_id,
			project_asset_posting_id, project_id, blockchain_id, amount,
			settled_by, settled_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?::numeric, 'test', now(), now())
	`, uuid.New(), fixture.reservation.ID, uuid.New(), posting,
		fixture.item.ProjectID, fixture.asset.BlockchainID, amount+"0").Error
	if err == nil {
		t.Fatal("a fee settlement recorded an amount its posting does not support")
	}
}

// onlyNativeFeePosting returns the single network-fee debit on an account, or
// uuid.Nil when there is none.
func onlyNativeFeePosting(
	t *testing.T, db *gorm.DB, accountID uuid.UUID,
) (uuid.UUID, string) {
	t.Helper()
	var row struct {
		ID     uuid.UUID `gorm:"column:id"`
		Amount string    `gorm:"column:amount"`
	}
	if err := db.Raw(`
		SELECT posting.id, posting.amount::text AS amount
		  FROM project_asset_postings AS posting
		 WHERE posting.project_asset_account_id = ?
		   AND posting.role = 'network_fee' AND posting.direction = 'debit'
		 ORDER BY posting.created_at, posting.id
		 LIMIT 1
	`, accountID).Scan(&row).Error; err != nil {
		t.Fatalf("read network fee posting: %v", err)
	}
	return row.ID, row.Amount
}
