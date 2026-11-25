package repositories_test

import (
	"math/big"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

// A settled sweep leg reorganised out and re-included elsewhere at another fee re-settles through the writer,
// and the ledger charges the fee the new block charged.
func TestAnEVMSweepLegReincludedAtAnotherFeeResettles(t *testing.T) {
	t.Parallel()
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

// Empty where the column is NULL.
type reincludedFeeRecord struct {
	Recorded  string `gorm:"column:recorded"`
	Posted    string `gorm:"column:posted"`
	Settled   string `gorm:"column:settled"`
	Incidents string `gorm:"column:incidents"`
}

func readReincludedFeeRecord(t *testing.T, sweep reorgedSweep) reincludedFeeRecord {
	t.Helper()
	var record reincludedFeeRecord
	if err := sweep.reorg.db.Raw(`
		SELECT COALESCE(reorg.reinclusion_fee_amount::text, '') AS recorded,
		       COALESCE(posting.amount::text || ':' || posting.direction || ':' || posting.role, '') AS posted,
		       (SELECT string_agg(settlement.amount::text, ',') FROM evm_sweep_fee_settlements AS settlement
		         WHERE settlement.evm_sweep_leg_execution_id = reorg.evm_sweep_leg_execution_id) AS settled,
		       COALESCE((SELECT string_agg(incident.amount::text, ',') FROM treasury_incidents AS incident
		                  WHERE incident.chain_transaction_id = reorg.chain_transaction_id
		                    AND incident.kind = 'fee_hold_overrun'), '') AS incidents
		  FROM evm_sweep_canonical_reorg_cases AS reorg
		  LEFT JOIN project_asset_postings AS posting ON posting.id = reorg.reinclusion_fee_posting_id
		 WHERE reorg.evm_sweep_leg_execution_id = ?
		 ORDER BY reorg.generation DESC LIMIT 1`, sweep.reorg.executionID).Scan(&record).Error; err != nil {
		t.Fatal(err)
	}
	return record
}

// A leg re-included elsewhere is charged that block's fee (an OP-stack L1 fee moves): its case records the fee beside
// the original settlement, and a fee past the leg's hold of 0.000021 is named by an incident, never refused.
func TestASweepLegReincludedAtAnotherFeeRecordsItBesideItsSettlement(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                       string
		first, again               string
		settled, charged, overruns string
		unknown                    bool
	}{
		{"under its hold", "21000000000000", "20000000000000", "0.000021", "0.00002", "", false},
		{"three times its hold", "21000000000000", "63000000000000", "0.000021", "0.000063", "-0.000042", false},
		// Incidents never change: the first inclusion's still names the transaction's overrun.
		{"past its hold both times", "21000000000001", "63000000000000", "0.000021000000000001", "0.000063",
			"-0.000000000000000001", false},
		// Nothing to compare or record, and nothing to hold the case open either.
		{"at a fee the chain did not report", "21000000000000", "63000000000000", "0.000021", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sweep := settleAndReorgSweepCharging(t, tc.first)
			block := advanceNativeFreshnessReference(t, sweep.prepared.nativeObservationFixture, 3)
			writeSweepCanonicalTransferAtBlock(t, sweep.prepared, block, sweep.attempt.TxHash,
				sweepReorgPrincipalAtomic, tc.again)
			if tc.unknown {
				testutil.MustExec(t, sweep.reorg.db, `UPDATE chain_transactions SET fee = NULL, raw_fee = NULL
					WHERE id = ?`, sweep.reorg.transactionID)
			}
			confirmReinclusion(t, sweep, block)

			if state := readSweepReorgState(t, sweep); state != (sweepReorgState{"resolved", "settled", 0}) {
				t.Fatalf("after the re-inclusion = %+v, want the case resolved, the leg settled, nothing frozen", state)
			}
			want := reincludedFeeRecord{Recorded: tc.charged, Settled: tc.settled, Incidents: tc.overruns}
			if !tc.unknown {
				want.Posted = tc.charged + ":debit:network_fee"
			}
			if record := readReincludedFeeRecord(t, sweep); record != want {
				t.Fatalf("the re-included fee's record = %+v, want %+v", record, want)
			}
			if claimed, err := claimPayoutBesideSweep(t, sweep); err != nil || !claimed {
				t.Fatalf("a payout on the thawed network = %v, %v; want it claimed", claimed, err)
			}
		})
	}
}
