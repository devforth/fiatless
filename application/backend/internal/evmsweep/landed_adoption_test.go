package evmsweep

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/solanaoutbound"
	"fiatless/internal/tasks"
	"fiatless/internal/testutil"
	"fiatless/internal/xrploutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A send the node answered ambiguously whose exact hash the scanner then stored: adopted, then settled.

type adoptionFixture interface {
	core() *consolidationCore
	// sendAmbiguously leaves one leg in reconciliation_required and returns its signed hash.
	sendAmbiguously(t *testing.T) string
	observeOutcome(t *testing.T, txHash string, feeAtomic int64, succeeded bool)
	laneTasks() []tasks.Task
}

type adoptionLane struct {
	name string
	fee  int64
	open func(t *testing.T) adoptionFixture
}

func adoptionLanes() []adoptionLane {
	return []adoptionLane{
		{name: "tron", fee: 100_000, open: func(t *testing.T) adoptionFixture {
			return newTronSweepFixture(t)
		}},
		{name: "solana", fee: 10_000, open: func(t *testing.T) adoptionFixture {
			return newSolanaSweepFixture(t, models.AssetStandardNative, true)
		}},
		{name: "xrpl", fee: xrplSweepFeeDrops, open: func(t *testing.T) adoptionFixture {
			return newXRPLSweepFixture(t)
		}},
	}
}

func TestALandedAmbiguousSendIsAdoptedAndSettles(t *testing.T) {
	t.Parallel()
	for _, lane := range adoptionLanes() {
		t.Run(lane.name, func(t *testing.T) {
			f := lane.open(t)
			c := f.core()
			hash := f.sendAmbiguously(t)
			f.observeOutcome(t, hash, lane.fee, true)

			// The wedge: settlement takes only broadcast legs, and the expiry exit refuses a landed one.
			runLaneTask(t, f.laneTasks(), "settlement")
			runLaneTask(t, f.laneTasks(), "expiry")
			requireLeg(t, c, "reconciliation_required", "active")

			// As the role the lane runs as, so a missing grant fails here and not on a deployment.
			testutil.WithPostgresRole(t, c.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				schemaOwner := c.executions.db
				c.executions.db = runtime
				defer func() { c.executions.db = schemaOwner }()
				runLaneTask(t, f.laneTasks(), "reconciliation")
			})
			requireLeg(t, c, "broadcast", "active")
			if got := c.scalar(t, `
				SELECT count(*) FROM evm_sweep_reconciliation_cases
				 WHERE blockchain_id = ? AND status = 'resolved'
				   AND resolution_code = 'observed_exact_transaction'`, c.blockchainID); got != 1 {
				t.Fatalf("%d cases resolved on the observed transaction, want 1", got)
			}

			runLaneTask(t, f.laneTasks(), "settlement")
			requireLeg(t, c, "settled", "consumed")
			if got := c.scalar(t, `
				SELECT count(*) FROM evm_sweep_items WHERE blockchain_id = ? AND status = 'settled'
			`, c.blockchainID); got != 1 {
				t.Fatal("the adopted sweep did not settle its item")
			}
			if got := c.scalar(t, `
				SELECT (settlement.amount * power(10::numeric, ?))::bigint
				  FROM evm_sweep_fee_settlements AS settlement
				 WHERE settlement.blockchain_id = ?`, c.seed.nativeDecimals, c.blockchainID,
			); got != lane.fee {
				t.Fatalf("the adopted leg charged %d atomic, want the landed fee %d", got, lane.fee)
			}
		})
	}
}

func TestAReorgedOrForeignHashIsNeverAdopted(t *testing.T) {
	t.Parallel()
	for _, lane := range adoptionLanes() {
		t.Run(lane.name+"/reverted", func(t *testing.T) {
			f := lane.open(t)
			c := f.core()
			hash := f.sendAmbiguously(t)
			c.writeRevertedTransaction(t, hash)

			runLaneTask(t, f.laneTasks(), "reconciliation")
			requireLeg(t, c, "reconciliation_required", "active")
			requireCaseUnclaimed(t, c)
		})
		t.Run(lane.name+"/wrong hash", func(t *testing.T) {
			f := lane.open(t)
			c := f.core()
			hash := f.sendAmbiguously(t)
			c.writeLandedTransaction(t, foreignHash(t, hash))

			runLaneTask(t, f.laneTasks(), "reconciliation")
			requireLeg(t, c, "reconciliation_required", "active")
			requireCaseUnclaimed(t, c)

			// The control: the same task adopts the exact hash once it lands.
			f.observeOutcome(t, hash, lane.fee, true)
			runLaneTask(t, f.laneTasks(), "reconciliation")
			requireLeg(t, c, "broadcast", "active")
		})
	}
}

// runLaneTask runs the worker's own scheduled task, found by name.
func runLaneTask(t *testing.T, scheduled []tasks.Task, suffix string) {
	t.Helper()
	for _, task := range scheduled {
		if strings.HasSuffix(task.Name, "-sweep-"+suffix) {
			if err := task.Do(context.Background()); err != nil {
				t.Fatalf("task %s: %v", task.Name, err)
			}
			return
		}
	}
	t.Fatalf("the lane schedules no %q task, so nothing ever runs it", suffix)
}

func requireLeg(t *testing.T, c *consolidationCore, execution, hold string) {
	t.Helper()
	var state struct {
		Execution string `gorm:"column:execution"`
		Hold      string `gorm:"column:hold"`
	}
	if err := c.db.Raw(`
		SELECT execution.status AS execution, reservation.status AS hold
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_fee_reservations AS reservation
		    ON reservation.id = execution.fee_reservation_id
		 WHERE execution.blockchain_id = ?`, c.blockchainID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	if state.Execution != execution || state.Hold != hold {
		t.Fatalf("leg %s with a %s hold, want %s with a %s hold",
			state.Execution, state.Hold, execution, hold)
	}
}

// requireCaseUnclaimed: an attempt spent on a leg with nothing to adopt would exhaust the case.
func requireCaseUnclaimed(t *testing.T, c *consolidationCore) {
	t.Helper()
	if got := c.scalar(t, `
		SELECT count(*) FROM evm_sweep_reconciliation_cases
		 WHERE blockchain_id = ? AND status = 'pending' AND attempt_count = 0`, c.blockchainID); got != 1 {
		t.Fatalf("%d untouched pending cases, want 1", got)
	}
}

func sendAmbiguously(t *testing.T, c *consolidationCore, process func(context.Context) error) string {
	t.Helper()
	if err := process(context.Background()); !errors.Is(err, ErrInitialBroadcastAmbiguous) {
		t.Fatalf("the refused send = %v, want %v", err, ErrInitialBroadcastAmbiguous)
	}
	return c.text(t, `
		SELECT intent.tx_hash
		  FROM evm_sweep_signed_transaction_intents AS intent
		  JOIN evm_sweep_leg_executions AS execution
		    ON execution.id = intent.evm_sweep_leg_execution_id
		 WHERE execution.blockchain_id = ? AND execution.status = 'reconciliation_required'
	`, c.blockchainID)
}

func (f *tronSweepFixture) sendAmbiguously(t *testing.T) string {
	t.Helper()
	f.sweepToReservation(t)
	// Tron's answer when the node already holds the bytes: they may well land.
	f.broadcaster.accepted, f.broadcaster.code = false, "DUP_TRANSACTION_ERROR"
	return sendAmbiguously(t, f.core(), f.worker.ProcessNext)
}

func (f *tronSweepFixture) laneTasks() []tasks.Task {
	return f.worker.Tasks(TronSweepTaskConfig{PollInterval: time.Minute})
}

func (f *solanaSweepFixture) sendAmbiguously(t *testing.T) string {
	t.Helper()
	f.broadcaster.echoOwnSignature = false
	f.broadcaster.outcome = solanaoutbound.SendRejected
	f.sweepToReservation(t)
	return sendAmbiguously(t, f.core(), f.worker.ProcessNext)
}

func (f *solanaSweepFixture) laneTasks() []tasks.Task {
	return f.worker.Tasks(SolanaSweepTaskConfig{PollInterval: time.Minute})
}

func (f *xrplSweepFixture) sendAmbiguously(t *testing.T) string {
	t.Helper()
	f.broadcaster.outcome = xrploutbound.SendRejected
	f.broadcaster.echoOwnHash = false
	f.broadcaster.reported = ""
	f.enrol(t)
	if err := f.worker.ReserveNext(context.Background()); err != nil {
		t.Fatalf("reserve the XRP consolidation: %v", err)
	}
	return sendAmbiguously(t, f.core(), f.worker.ProcessNext)
}

func (f *xrplSweepFixture) laneTasks() []tasks.Task {
	return f.worker.Tasks(XRPLSweepTaskConfig{PollInterval: time.Minute})
}

// foreignHash differs from ours in its last digit only, in the same family spelling.
func foreignHash(t *testing.T, hash string) string {
	t.Helper()
	last := hash[len(hash)-1]
	replacement := byte('0')
	if last == '0' {
		replacement = '1'
	}
	return hash[:len(hash)-1] + string(replacement)
}

// writeLandedTransaction stores a confirmed transaction in the head block, as the scanner would.
func (c *consolidationCore) writeLandedTransaction(t *testing.T, txHash string) {
	t.Helper()
	testutil.MustExec(t, c.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, sender_address,
			effective_policy_id, effective_policy_version,
			confirmation_mode, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) SELECT ?, ?, ?, block.id, block.position, block.block_hash, 'confirmed', TRUE, ?,
		         ?, 1, 'count', 1, 1, 0, 100, now(), now(), false, now(), now()
		    FROM chain_blocks AS block WHERE block.id = ?`,
		uuid.New(), c.blockchainID, txHash, c.seed.depositAddress, c.policyID, c.blockID)
}

// writeRevertedTransaction stores what the scanner leaves after a reorg drops a transaction.
func (c *consolidationCore) writeRevertedTransaction(t *testing.T, txHash string) {
	t.Helper()
	testutil.MustExec(t, c.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, state, effective_policy_id, effective_policy_version,
			confirmation_mode, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, reverted_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, 'reverted', ?, 1, 'count', 1, 0, 1, 0, now(), now(), false, now(), now())`,
		uuid.New(), c.blockchainID, txHash, c.policyID)
}
