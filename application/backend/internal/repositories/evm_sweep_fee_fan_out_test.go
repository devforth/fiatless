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

// TestEVMSweepFeeSettlementRequiresAnActiveHold proves a fee hold can be drawn
// down exactly once. A leg's real settlement above already consumed this
// hold, so a second settlement against it is refused -- by
// protect_evm_sweep_fee_settlement's hold-status guard (migrations/8_...:2545,
// "requires an active fee reservation"), before the trigger ever reaches the
// posting/amount check a few lines further down.
//
// Renamed from TestEVMSweepFeeSettlementRequiresItsExactPosting: that name
// promised a posting/amount proof, but the second insert's fabricated
// project_asset_posting_id (uuid.New()) is never evaluated -- the hold-status
// guard fires first. See TestEVMSweepFeeSettlementRefusesAPostingFromADifferentAccount
// for the posting guard.
func TestEVMSweepFeeSettlementRequiresAnActiveHold(t *testing.T) {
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
	// protect_evm_sweep_fee_settlement checks the hold's status before it ever
	// looks at project_asset_posting_id, and the real settlement above already
	// consumed this hold -- so this must be the "hold no longer active" refusal,
	// not an FK violation on the fabricated posting id that the trigger never
	// gets far enough to evaluate.
	if !strings.Contains(err.Error(), "EVM sweep fee settlement requires an active fee reservation") {
		t.Fatalf("insert was refused for the wrong reason: %v", err)
	}

	// The hold is terminal now, so it can acquire no further fees at all.
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE id = ? AND status = 'consumed'
	`, hold.ID); got != 1 {
		t.Fatal("the single-leg sweep did not consume its hold")
	}
}

// TestEVMSweepFeeSettlementRefusesAPostingFromADifferentAccount proves a fee
// settlement cannot claim a posting belonging to a different hold's account.
//
// Reaching the posting guard specifically (rather than the earlier "hold must
// be active" guard proven in TestEVMSweepFeeSettlementRequiresAnActiveHold)
// needs a hold that is still active, which the fully-settled fixture cannot
// supply -- settlement is what consumes it. So this uses a second,
// independent broadcast-only fixture for an active hold and cites the FIRST
// fixture's real, already-settled posting.
//
// Renamed from TestEVMSweepFeeSettlementRefusesAmountThatIsNotThePosting: the
// guard at migrations/8_...:2565-2570 is one RAISE over five OR'd clauses, and
// this fixture trips two of them independently -- posting_account IS DISTINCT
// FROM hold_account (:2568, "posting" is settled's account, not fresh's) AND
// posting_amount IS DISTINCT FROM NEW.amount (:2570, the amount+"0" below).
// Deleting the :2570 amount clause from the trigger leaves this test passing
// unchanged, so it does not isolate the amount check -- only the
// account-mismatch half of the guard is proven here. See the comment on the
// assertion below for what isolating :2570 alone would take.
func TestEVMSweepFeeSettlementRefusesAPostingFromADifferentAccount(t *testing.T) {
	settled, _ := newSettledSweepFixture(t)
	posting, amount := onlyNativeFeePosting(t, settled.db, settled.account.ID)
	if posting == uuid.Nil {
		t.Fatal("the settled sweep wrote no network fee posting")
	}

	fresh, freshPrepared := seedBroadcastSweep(t)
	err := fresh.db.Exec(`
		INSERT INTO evm_sweep_fee_settlements (
			id, fee_reservation_id, evm_sweep_leg_execution_id,
			project_asset_posting_id, project_id, blockchain_id, amount,
			settled_by, settled_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?::numeric, 'test', now(), now())
	`, uuid.New(), fresh.reservation.ID, freshPrepared.ExecutionID, posting,
		fresh.item.ProjectID, fresh.asset.BlockchainID, amount+"0").Error
	if err == nil {
		t.Fatal("a fee settlement recorded against a posting it does not support")
	}
	// fresh's hold is still active and freshPrepared's execution is broadcast on
	// that exact hold, so neither of the two earlier guards (hold status,
	// execution/hold linkage) can be what fires -- only the posting match can,
	// since "posting" belongs to settled's account, not fresh's. The amount+"0"
	// above is NOT what isolates this: "posting" already fails the account
	// clause regardless of amount, so this proves the account-mismatch half of
	// the guard, not the amount clause specifically. Deleting the trigger's
	// amount check (migrations/8_..._up.sql:2570,
	// "posting_amount IS DISTINCT FROM NEW.amount") would not make this test
	// fail.
	if !strings.Contains(err.Error(),
		"EVM sweep fee settlement requires the exact native-fee debit on its hold account") {
		t.Fatalf("insert was refused for the wrong reason: %v", err)
	}

	// GAP, recorded rather than fixed in this round (Task 11, fix round 1):
	// nothing in this file isolates the amount clause (:2570) on its own. That
	// needs a hold that is still active AND a resolvable posting sharing that
	// hold's account/asset -- which no single-leg fixture can produce, because
	// a network-fee posting is only created at settlement, and settlement is
	// exactly what consumes the hold. Proving :2570 in isolation needs a
	// two-leg fixture: leg 1 settled (so a same-account posting exists) while
	// leg 2's hold is still active. Deliberately not built here -- it is real
	// fixture work for its own task, not a fix-round patch.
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
