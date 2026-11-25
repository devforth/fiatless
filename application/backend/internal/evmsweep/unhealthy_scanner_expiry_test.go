package evmsweep

import (
	"testing"

	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	xrplruntime "fiatless/internal/chainsync/xrpl/runtime"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var expiryProofLanes = []struct {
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
			f.blockchainID))+1+solanaruntime.MaxReorgDepthCeiling)
		return f
	}},
}

// A halted, fenced, stale or failing scanner may rewind what it read past the horizon and find the bytes there.
func TestAnUnhealthyXRPLOrSolanaScannerProvesNoExpiry(t *testing.T) {
	t.Parallel()
	for _, lane := range expiryProofLanes {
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

// The lanes' rule for a lagging scanner: a block short of the count proves the expiry, the count itself does not.
func TestAnXRPLOrSolanaScannerInsideTheCountProvesExpiry(t *testing.T) {
	t.Parallel()
	const required = 3
	for _, lane := range expiryProofLanes {
		t.Run(lane.name, func(t *testing.T) {
			f := lane.open(t)
			c := f.core()
			deepenCountPolicy(t, c.db, c.blockchainID, required)

			testutil.SetCheckpoint(t, c.db, c.blockchainID, lane.stream, "scanner_lag = 3")
			runLaneTask(t, f.laneTasks(), "expiry")
			requireLeg(t, c, "reconciliation_required", "active")

			testutil.SetCheckpoint(t, c.db, c.blockchainID, lane.stream, "scanner_lag = 2")
			runLaneTask(t, f.laneTasks(), "expiry")
			requireLeg(t, c, "expired_unsent", "released")
		})
	}
}

func deepenCountPolicy(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, required int) {
	t.Helper()
	policyID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO confirmation_policies (
			id, blockchain_id, version, mode, required_confirmation_count,
			created_by, change_reason, activated_at, created_at)
		SELECT ?, ?, max(version) + 1, 'count', ?, 'lag-test', 'deeper confirmations', now(), now()
		  FROM confirmation_policies WHERE blockchain_id = ?`,
		policyID, blockchainID, required, blockchainID)
	testutil.MustExec(t, db, `
		UPDATE confirmation_policy_heads AS head
		   SET policy_id = policy.id, policy_version = policy.version,
		       activated_at = clock_timestamp(), updated_at = clock_timestamp()
		  FROM confirmation_policies AS policy
		 WHERE policy.id = ? AND head.blockchain_id = policy.blockchain_id`, policyID)
}
