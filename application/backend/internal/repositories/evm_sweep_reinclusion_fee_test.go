package repositories_test

import (
	"math/big"
	"testing"

	"github.com/google/uuid"
)

// A settled sweep leg reorganised out and re-included elsewhere at another fee re-settles through the writer,
// and the ledger charges the fee the new block charged.
func TestAnEVMSweepLegReincludedAtAnotherFeeResettles(t *testing.T) {
	fixture, prepared := seedBroadcastSweep(t)
	writeSweepCanonicalTransfer(t, fixture, prepared.TxHash, sweepReorgPrincipalAtomic, sweepReorgFeeAtomic)
	if _, err := settleSweepOnce(t, fixture); err != nil {
		t.Fatalf("link canonical sweep transfer: %v", err)
	}
	advanceConfirmationCheckpoint(t, fixture.db, fixture.checkpoint.ID, fixture.block.Position+2, fixture.block.Position+2)
	confirmSweepThroughRuntime(t, fixture.db, fixture.asset.BlockchainID)
	if settled, err := settleSweepOnce(t, fixture); err != nil || !settled.Settled {
		t.Fatalf("settle canonical sweep transfer: %+v %v", settled, err)
	}
	reorg := sweepReorgFixture{
		db: fixture.db, blockchainID: fixture.asset.BlockchainID, executionID: prepared.ExecutionID,
		blockPosition: fixture.block.Position, checkpointID: fixture.checkpoint.ID,
	}
	var transaction struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := fixture.db.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		fixture.asset.BlockchainID, prepared.TxHash).Scan(&transaction).Error; err != nil {
		t.Fatal(err)
	}
	reorg.transactionID = transaction.ID
	reorgSweepTransaction(t, reorg)
	assertSweepExecutionStatus(t, fixture.db, prepared.ExecutionID, "reorg_pending")

	// Three blocks later, where the same bytes cost 26250000000000 wei instead of 21000000000000.
	const reincludedFeeAtomic = "26250000000000"
	block := advanceNativeFreshnessReference(t, fixture.nativeObservationFixture, 3)
	writeSweepCanonicalTransferAtBlock(t, fixture, block, prepared.TxHash, sweepReorgPrincipalAtomic, reincludedFeeAtomic)
	advanceConfirmationCheckpoint(t, fixture.db, fixture.checkpoint.ID, block.Position+2, block.Position+2)
	confirmSweepThroughRuntime(t, fixture.db, fixture.asset.BlockchainID)

	assertSweepExecutionStatus(t, fixture.db, prepared.ExecutionID, "settled")
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_canonical_reorg_cases
		 WHERE evm_sweep_leg_execution_id = ? AND status = 'resolved'`, prepared.ExecutionID); got != 1 {
		t.Fatalf("resolved reorg cases = %d, want 1", got)
	}
	if frozen := sweepScalar(t, fixture.db, `SELECT count(*) FROM project_asset_accounts WHERE status <> 'active'`); frozen != 0 {
		t.Fatalf("%d accounts stay frozen after the re-inclusion", frozen)
	}
	want := new(big.Rat).Neg(new(big.Rat).SetFrac(big.NewInt(26_250_000_000_000), big.NewInt(1_000_000_000_000_000_000)))
	if got := sweepTransactionNet(t, fixture.db, reorg.transactionID); got.Cmp(want) != 0 {
		t.Fatalf("re-settled net = %s, want the new fee %s", got.RatString(), want.RatString())
	}
}
