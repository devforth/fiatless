package repositories_test

import (
	"context"
	"strings"
	"testing"

	"fiatless/internal/confirmationworker"
	"fiatless/internal/evmsweep"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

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

func TestEVMSweepFeeSettlementRequiresAnActiveHold(t *testing.T) {
	t.Parallel()
	fixture, prepared := newSettledSweepFixture(t)
	hold := fixture.reservation

	posting, amount := onlyNativeFeePosting(t, fixture.db, fixture.account.ID)
	if posting == uuid.Nil {
		t.Fatal("the settled sweep wrote no network fee posting")
	}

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

	err := fixture.db.Exec(`
		INSERT INTO evm_sweep_fee_settlements (
			id, fee_reservation_id, evm_sweep_leg_execution_id,
			project_asset_posting_id, blockchain_id, amount,
			settled_by, settled_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?::numeric, 'test', now(), now())
	`, uuid.New(), hold.ID, prepared.ExecutionID, uuid.New(),
		fixture.asset.BlockchainID, amount).Error
	if err == nil {
		t.Fatal("a leg recorded a second fee settlement")
	}
	// The hold's status is checked before the posting id is read, so the fabricated id is never evaluated.
	if !strings.Contains(err.Error(), "EVM sweep fee settlement requires an active fee reservation") {
		t.Fatalf("insert was refused for the wrong reason: %v", err)
	}

	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE id = ? AND status = 'consumed'
	`, hold.ID); got != 1 {
		t.Fatal("the single-leg sweep did not consume its hold")
	}
}

// Proves the account clause only: the fixture also breaks the amount clause, which stays untested alone.
func TestEVMSweepFeeSettlementRefusesAPostingFromADifferentAccount(t *testing.T) {
	t.Parallel()
	settled, _ := newSettledSweepFixture(t)
	posting, amount := onlyNativeFeePosting(t, settled.db, settled.account.ID)
	if posting == uuid.Nil {
		t.Fatal("the settled sweep wrote no network fee posting")
	}

	fresh, freshPrepared := seedBroadcastSweep(t)
	err := fresh.db.Exec(`
		INSERT INTO evm_sweep_fee_settlements (
			id, fee_reservation_id, evm_sweep_leg_execution_id,
			project_asset_posting_id, blockchain_id, amount,
			settled_by, settled_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?::numeric, 'test', now(), now())
	`, uuid.New(), fresh.reservation.ID, freshPrepared.ExecutionID, posting,
		fresh.asset.BlockchainID, amount+"0").Error
	if err == nil {
		t.Fatal("a fee settlement recorded against a posting it does not support")
	}
	if !strings.Contains(err.Error(),
		"EVM sweep fee settlement requires the exact native-fee debit on its hold account") {
		t.Fatalf("insert was refused for the wrong reason: %v", err)
	}
}

// uuid.Nil when the account has no network-fee debit.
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
