package evmsweep

import (
	"testing"

	xrplruntime "fiatless/internal/chainsync/xrpl/runtime"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// A halted, fenced, stale or failing scanner may rewind what it read past the horizon and find the bytes there.
func TestAnUnhealthyXRPLOrSolanaScannerProvesNoExpiry(t *testing.T) {
	for _, lane := range []struct {
		name, stream, refusal string
		// open leaves one leg ambiguous and a healthy scanner past its horizon.
		open func(t *testing.T) adoptionFixture
	}{
		{"xrpl", XRPLProfile.CheckpointStream, "last ledger", func(t *testing.T) adoptionFixture {
			f := newXRPLSweepFixture(t)
			f.sendAmbiguously(t)
			f.advanceChain(t, f.scalar(t, `
				SELECT last_ledger_sequence FROM xrpl_sweep_transaction_intents WHERE blockchain_id = ?`,
				f.blockchainID)+int64(xrplruntime.MaxReorgDepth))
			return f
		}},
		{"solana", SolanaProfile.CheckpointStream, "blockhash horizon", func(t *testing.T) adoptionFixture {
			f := newSolanaSweepFixture(t, models.AssetStandardNative, true)
			f.sendAmbiguously(t)
			f.advanceChain(t, uint64(f.scalar(t, `
				SELECT last_valid_block_height FROM solana_sweep_transaction_intents WHERE blockchain_id = ?`,
				f.blockchainID))+1)
			return f
		}},
	} {
		for _, state := range testutil.UnhealthyCheckpoints {
			t.Run(lane.name+"/"+state.Name, func(t *testing.T) {
				f := lane.open(t)
				c := f.core()
				testutil.SetCheckpoint(t, c.db, c.blockchainID, lane.stream, state.Set)

				runLaneTask(t, f.laneTasks(), "expiry")
				requireLeg(t, c, "reconciliation_required", "active")
				requireSweepRefusal(t, c.db.Exec(`
					UPDATE evm_sweep_leg_executions SET status = 'expired_unsent', updated_at = clock_timestamp()
					 WHERE blockchain_id = ?`, c.blockchainID).Error, "55000", lane.refusal)

				// The control, as the lane's role: the scanner's next successful step makes the same chain a proof.
				testutil.SetCheckpoint(t, c.db, c.blockchainID, lane.stream, testutil.HealthyCheckpoint)
				testutil.WithPostgresRole(t, c.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
					schemaOwner := c.executions.db
					c.executions.db = runtime
					defer func() { c.executions.db = schemaOwner }()
					runLaneTask(t, f.laneTasks(), "expiry")
				})
				requireLeg(t, c, "expired_unsent", "released")
			})
		}
	}
}
