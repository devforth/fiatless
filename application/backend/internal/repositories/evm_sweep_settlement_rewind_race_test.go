package repositories_test

import (
	"context"
	"testing"
	"time"

	"fiatless/internal/confirmationworker"
	"fiatless/internal/evmsweep"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// A login as fiatless_runtime, not SET ROLE on one connection, so a goroutine can settle on it.
func runtimeLogin(t *testing.T, db *gorm.DB) *gorm.DB {
	t.Helper()
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, db, testutil.PostgresRuntimeRole)),
		&gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if sqlDB, err := runtime.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return runtime
}

// The scanner's spend fence (markReorgPending), committed before every rewind.
func fenceSweepNetwork(db *gorm.DB, checkpointID uuid.UUID) error {
	return db.Transaction(func(fence *gorm.DB) error { return fenceSweepNetworkIn(fence, checkpointID) })
}

// The fence's transaction: the row locked FOR UPDATE, so it lands only after every reader, then marked.
func fenceSweepNetworkIn(tx *gorm.DB, checkpointID uuid.UUID) error {
	if err := tx.Exec(`SELECT id FROM chain_sync_checkpoints WHERE id = ? FOR UPDATE`, checkpointID).
		Error; err != nil {
		return err
	}
	return tx.Exec(`
		UPDATE chain_sync_checkpoints
		   SET scanner_stale = TRUE, scanner_lag = NULL, last_error = 'reorg_projection_pending',
		       updated_at = CURRENT_TIMESTAMP
		 WHERE id = ?`, checkpointID).Error
}

// The scanner's rewind transaction: its checkpoint first, the transaction reverted and projected at the
// transaction's own clock, the events orphaned, the fence lifted.
func rewindSweepIn(tx *gorm.DB, checkpointID, transactionID uuid.UUID) error {
	if err := tx.Exec(`SELECT id FROM chain_sync_checkpoints WHERE id = ? FOR UPDATE`, checkpointID).
		Error; err != nil {
		return err
	}
	processor, err := confirmationworker.NewProcessor(tx, "sweep-rewind-race-worker")
	if err != nil {
		return err
	}
	var now time.Time
	if err := tx.Raw(`SELECT CURRENT_TIMESTAMP`).Scan(&now).Error; err != nil {
		return err
	}
	if err := tx.Exec(`
		UPDATE chain_transactions
		   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL,
		       inclusion_block_hash = NULL, current_confirmation_count = 0,
		       remaining_confirmation_count = required_confirmation_count, progress_percent = 0,
		       required_position = NULL, processed_position = NULL, confirmation_calculated_at = ?,
		       scanner_stale = TRUE, scanner_lag = NULL, reverted_at = ?, updated_at = ?
		 WHERE id = ? AND state <> 'reverted'`, now, now, now, transactionID).Error; err != nil {
		return err
	}
	if err := processor.ReverseReorgTx(context.Background(), tx, transactionID, now); err != nil {
		return err
	}
	if err := tx.Exec(`
		UPDATE chain_events SET status = 'orphaned', finality = 'provisional', updated_at = ?
		 WHERE chain_transaction_id = ?`, now, transactionID).Error; err != nil {
		return err
	}
	return tx.Exec(`
		UPDATE chain_sync_checkpoints
		   SET scanner_stale = FALSE, scanner_lag = 0, last_error = NULL, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ?`, checkpointID).Error
}

// Waits until n sessions of this test's database wait on a lock, or done reports first.
func waitForLockWaiters(t *testing.T, db *gorm.DB, n int64, done <-chan struct{}) bool {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		// pg_locks, not wait_event: another role's activity row hides it from this login.
		if sweepScalar(t, db, `SELECT count(DISTINCT lock.pid) FROM pg_locks AS lock
			JOIN pg_stat_activity AS activity ON activity.pid = lock.pid
			WHERE NOT lock.granted AND activity.datname = current_database()`) >= n {
			return true
		}
		select {
		case <-done:
			return false
		case <-time.After(5 * time.Millisecond):
		}
	}
	t.Fatalf("%d sessions never waited on a lock", n)
	return false
}

// The id a held transaction's lock waiters queue on.
func heldXID(t *testing.T, tx *gorm.DB) string {
	t.Helper()
	var xid string
	if err := tx.Raw(`SELECT txid_current()::text`).Scan(&xid).Error; err != nil {
		t.Fatal(err)
	}
	return xid
}

// Waits until a session waits on the transaction xid, or done reports first.
func waitForWaiterOn(t *testing.T, db *gorm.DB, xid string, done <-chan struct{}) bool {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if sweepScalar(t, db, `SELECT count(*) FROM pg_locks
			WHERE locktype = 'transactionid' AND transactionid::text = ? AND NOT granted`, xid) > 0 {
			return true
		}
		select {
		case <-done:
			return false
		case <-time.After(5 * time.Millisecond):
		}
	}
	t.Fatalf("nothing ever waited on transaction %s", xid)
	return false
}

type settlementOutcome struct {
	result evmsweep.SweepSettlementResult
	err    error
}

// The settlement pass, as the runtime role, on its own connection; done closes once it returned.
func settleConcurrently(
	t *testing.T, fixture preparedFixture,
) (<-chan settlementOutcome, <-chan struct{}) {
	t.Helper()
	store, err := evmsweep.NewExecutionStore(runtimeLogin(t, fixture.db), sweepPolicySet(t, fixture.asset),
		fixture.resolver)
	if err != nil {
		t.Fatal(err)
	}
	outcome := make(chan settlementOutcome, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		result, err := store.SettleNextCanonicalSweep(context.Background(), sweepSettlementWorker,
			[]uuid.UUID{fixture.asset.BlockchainID})
		outcome <- settlementOutcome{result, err}
	}()
	return outcome, done
}

// The scanner's fence, then its rewind, on their own connection; done closes once both returned.
func rewindConcurrently(fixture preparedFixture, transactionID uuid.UUID) (<-chan error, <-chan struct{}) {
	rewound := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := fenceSweepNetwork(fixture.db, fixture.checkpoint.ID); err != nil {
			rewound <- err
			return
		}
		rewound <- fixture.db.Transaction(func(tx *gorm.DB) error {
			return rewindSweepIn(tx, fixture.checkpoint.ID, transactionID)
		})
	}()
	return rewound, done
}

type raceLeg struct {
	Transaction string  `gorm:"column:transaction_state"`
	Execution   string  `gorm:"column:execution_status"`
	Allocation  string  `gorm:"column:allocation_status"`
	Hold        string  `gorm:"column:hold"`
	Item        string  `gorm:"column:item"`
	Case        *string `gorm:"column:case_status"`
	Frozen      int64   `gorm:"column:frozen"`
	Settlements int64   `gorm:"column:settlements"`
}

func readRaceLeg(t *testing.T, fixture preparedFixture, executionID, transactionID uuid.UUID) raceLeg {
	t.Helper()
	var leg raceLeg
	if err := fixture.db.Raw(`
		SELECT transaction.state AS transaction_state, execution.status AS execution_status,
		       allocation.status AS allocation_status, reservation.status AS hold, item.status AS item,
		       (SELECT status FROM evm_sweep_canonical_reorg_cases WHERE evm_sweep_leg_execution_id = execution.id
		         ORDER BY generation DESC LIMIT 1) AS case_status,
		       (SELECT count(*) FROM project_asset_accounts
		         WHERE blockchain_id = execution.blockchain_id AND status = 'frozen') AS frozen,
		       (SELECT count(*) FROM evm_sweep_fee_settlements
		         WHERE evm_sweep_leg_execution_id = execution.id) AS settlements
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_items AS item ON item.id = execution.evm_sweep_item_id
		  JOIN evm_sweep_fee_reservations AS reservation ON reservation.evm_sweep_item_id = item.id
		  JOIN evm_sweep_nonce_allocations AS allocation ON allocation.evm_sweep_leg_execution_id = execution.id
		  JOIN chain_transactions AS transaction ON transaction.id = ?
		 WHERE execution.id = ?`, transactionID, executionID).Scan(&leg).Error; err != nil {
		t.Fatal(err)
	}
	return leg
}

// A broadcast leg whose transfer confirmed and posted, linked at detection; settlement has not run since.
func confirmedUnsettledSweep(t *testing.T) (preparedFixture, evmsweep.PreparedSweepAttempt, uuid.UUID) {
	t.Helper()
	fixture, prepared := seedBroadcastSweep(t)
	writeSweepCanonicalTransfer(t, fixture, prepared.TxHash, sweepReorgPrincipalAtomic, sweepReorgFeeAtomic)
	if _, err := settleSweepOnce(t, fixture); err != nil {
		t.Fatalf("link the sweep's transfer at detection: %v", err)
	}
	advanceConfirmationCheckpoint(t, fixture.db, fixture.checkpoint.ID,
		fixture.block.Position+2, fixture.block.Position+2)
	confirmSweepThroughRuntime(t, fixture.db, fixture.asset.BlockchainID)
	transactionID := sweepIDScalar(t, fixture.db, `SELECT id FROM chain_transactions
		WHERE blockchain_id = ? AND tx_hash = ?`, fixture.asset.BlockchainID, prepared.TxHash)
	return fixture, prepared, transactionID
}

func sweepIDScalar(t *testing.T, db *gorm.DB, query string, args ...any) uuid.UUID {
	t.Helper()
	var row struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := db.Raw(query, args...).Scan(&row).Error; err != nil || row.ID == uuid.Nil {
		t.Fatalf("read id: %s %v", row.ID, err)
	}
	return row.ID
}

// The lane with the leg's nonce free on chain: how many times it sends the leg's exact bytes.
func resendsWithTheNonceFree(
	t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt,
) int {
	t.Helper()
	var signed types.Transaction
	if err := signed.UnmarshalBinary(prepared.SignedTransactionBytes()); err != nil {
		t.Fatal(err)
	}
	node := &recoveryNode{canonicalNonce: signed.Nonce(), pending: signed.Nonce(), baseFee: signed.GasFeeCap()}
	healSweepCheckpoint(t, reorgedSweep{reorg: sweepReorgFixture{db: fixture.db,
		blockchainID: fixture.asset.BlockchainID, checkpointID: fixture.checkpoint.ID}})
	time.Sleep(recoveryRetryDelay + 5*time.Millisecond)
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runReconciliation(newRecoveryWorker(t, runtime, fixture, node)); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	})
	sent := 0
	for _, wire := range node.sent {
		if string(wire) == string(prepared.SignedTransactionBytes()) {
			sent++
		}
	}
	return sent
}

// Another lane holds the item's session row (the broadcast holds it across its node call); the settlement read its
// candidate and waits on it while the scanner fences and rewinds. The settlement goes first, then the case opens.
func TestASettlementWaitingOnTheMoneyPathKeepsTheRewindBehindIt(t *testing.T) {
	t.Parallel()
	fixture, prepared, transactionID := confirmedUnsettledSweep(t)

	holder := fixture.db.Begin()
	if err := holder.Exec(`SELECT id FROM evm_sweep_sessions WHERE id = ? FOR UPDATE`,
		fixture.item.SessionID).Error; err != nil {
		t.Fatal(err)
	}
	outcome, settled := settleConcurrently(t, fixture)
	waitForLockWaiters(t, fixture.db, 1, settled)
	rewound, rewinding := rewindConcurrently(fixture, transactionID)
	waitForLockWaiters(t, fixture.db, 2, rewinding)
	if err := holder.Commit().Error; err != nil {
		t.Fatal(err)
	}
	got := <-outcome
	rewindErr := <-rewound
	leg := readRaceLeg(t, fixture, prepared.ExecutionID, transactionID)
	t.Logf("settlement %+v err=%v; rewind err=%v; leg %+v", got.result, got.err, rewindErr, leg)

	if leg.Execution == "settled" && leg.Case == nil {
		t.Fatalf("the leg settled against a transaction the rewind reverted (%s) and no case names it: %+v",
			leg.Transaction, leg)
	}
	if rewindErr != nil {
		t.Fatalf("the rewind failed, which halts the scanner: %v", rewindErr)
	}
	if got.err != nil || !got.result.Settled || leg.Transaction != "reverted" || leg.Execution != "reorg_pending" ||
		leg.Case == nil || *leg.Case != "open" || leg.Frozen == 0 {
		t.Fatalf("settlement %+v %v, leg %+v: want the settlement first, then the rewind's case over it",
			got.result, got.err, leg)
	}
	if sent := resendsWithTheNonceFree(t, fixture, prepared); sent != 1 {
		t.Fatalf("the reorged leg's bytes were sent %d times with its nonce free, want 1", sent)
	}
}

// The rewind runs between the settlement's read and its locks: the leg stays broadcast, nothing is charged,
// and the lane sends its bytes again.
func TestARewindBetweenTheSettlementsReadAndItsLocksLeavesTheLegUnsettled(t *testing.T) {
	t.Parallel()
	fixture, prepared, transactionID := confirmedUnsettledSweep(t)

	// Its fence is left out: the settlement read before it, which this ordering stands in for.
	rewind := fixture.db.Begin()
	if err := rewindSweepIn(rewind, fixture.checkpoint.ID, transactionID); err != nil {
		rewind.Rollback()
		t.Fatalf("the rewind: %v", err)
	}
	outcome, settled := settleConcurrently(t, fixture)
	if !waitForLockWaiters(t, fixture.db, 1, settled) {
		rewind.Rollback()
		t.Fatalf("the settlement never waited on the rewind: %+v", <-outcome)
	}
	if err := rewind.Commit().Error; err != nil {
		t.Fatal(err)
	}
	got := <-outcome
	leg := readRaceLeg(t, fixture, prepared.ExecutionID, transactionID)
	t.Logf("settlement %+v err=%v; leg %+v", got.result, got.err, leg)

	if got.err != nil || got.result.Settled || leg.Transaction != "reverted" || leg.Execution != "broadcast" ||
		leg.Allocation != "broadcast" || leg.Hold != "active" || leg.Item != "reserved" ||
		leg.Settlements != 0 || leg.Case != nil || leg.Frozen != 0 {
		t.Fatalf("settlement %+v %v, leg %+v: want nothing settled against the reverted transaction",
			got.result, got.err, leg)
	}
	if sent := resendsWithTheNonceFree(t, fixture, prepared); sent != 1 {
		t.Fatalf("the unsettled leg's bytes were sent %d times with its nonce free, want 1", sent)
	}
}

// The fence lands between the settlement's read and its locks, and the rewind starts behind the settlement: the
// settlement charges nothing, so the rewind finds no leg its clock would stamp backwards.
func TestASettlementOnAFencedNetworkChargesNothing(t *testing.T) {
	t.Parallel()
	fixture, prepared, transactionID := confirmedUnsettledSweep(t)

	holder := fixture.db.Begin()
	if err := holder.Exec(`SELECT id FROM evm_sweep_sessions WHERE id = ? FOR UPDATE`,
		fixture.item.SessionID).Error; err != nil {
		t.Fatal(err)
	}
	holderXID := heldXID(t, holder)
	fence := fixture.db.Begin()
	if err := fenceSweepNetworkIn(fence, fixture.checkpoint.ID); err != nil {
		fence.Rollback()
		t.Fatal(err)
	}
	outcome, settled := settleConcurrently(t, fixture)
	if !waitForWaiterOn(t, fixture.db, heldXID(t, fence), settled) {
		fence.Rollback()
		t.Fatalf("the settlement never waited on the fence: %+v", <-outcome)
	}
	if err := fence.Commit().Error; err != nil {
		t.Fatal(err)
	}
	// Now the settlement either refused at the fence or holds the checkpoint and waits on the session row.
	waitForWaiterOn(t, fixture.db, holderXID, settled)
	rewound := make(chan error, 1)
	rewinding := make(chan struct{})
	go func() {
		defer close(rewinding)
		rewound <- fixture.db.Transaction(func(tx *gorm.DB) error {
			return rewindSweepIn(tx, fixture.checkpoint.ID, transactionID)
		})
	}()
	select {
	case <-settled:
	default:
		waitForLockWaiters(t, fixture.db, 2, rewinding)
	}
	if err := holder.Commit().Error; err != nil {
		t.Fatal(err)
	}
	got := <-outcome
	rewindErr := <-rewound
	leg := readRaceLeg(t, fixture, prepared.ExecutionID, transactionID)
	t.Logf("settlement %+v err=%v; rewind err=%v; leg %+v", got.result, got.err, rewindErr, leg)
	if rewindErr != nil {
		t.Fatalf("the rewind failed, which halts the scanner: %v", rewindErr)
	}
	if got.err != nil || got.result.Settled || leg.Execution != "broadcast" || leg.Settlements != 0 ||
		leg.Case != nil {
		t.Fatalf("settlement %+v %v, leg %+v: want nothing charged on a fenced network", got.result, got.err, leg)
	}
}

// A native sweep on a second network, broadcast, its transfer linked at detection and then confirmed and posted.
func confirmedSecondNetworkSweep(t *testing.T, db *gorm.DB) (uuid.UUID, uuid.UUID) {
	t.Helper()
	asset, block, policyID := seedSecondSweepNetwork(t, db)
	itemID := reserveSecondNetworkNativeSweep(t, db, asset, block, policyID)
	walletID := sweepIDScalar(t, db, `SELECT deposit.wallet_id AS id FROM evm_sweep_items AS item
		JOIN deposit_wallets AS deposit ON deposit.id = item.deposit_wallet_id WHERE item.id = ?`, itemID)
	store, err := evmsweep.NewExecutionStore(db, twoNetworkPolicies(t),
		&preparationResolver{signer: sweepFixtureSignerForWallet(t, db, walletID)})
	if err != nil {
		t.Fatal(err)
	}
	networks := []uuid.UUID{asset.BlockchainID}
	lease, err := store.ClaimPreparation(t.Context(), "second-preparer", time.Minute, networks)
	if err != nil {
		t.Fatalf("claim the second network's leg: %v", err)
	}
	prepared, err := store.PrepareSignedAttempt(t.Context(), *lease, nativeNonceObservation(t, db, *lease, 0))
	if err != nil {
		t.Fatalf("sign the second network's leg: %v", err)
	}
	if err := store.BroadcastInitial(t.Context(), *prepared, 30*time.Second, time.Second,
		func(context.Context, []byte) (string, error) { return prepared.TxHash, nil }); err != nil {
		t.Fatalf("send the second network's leg: %v", err)
	}
	principal := sweepScalarText(t, db, `SELECT amount_atomic::text FROM evm_sweep_native_plans WHERE id = ?`,
		lease.PlanID)
	writeSweepCanonicalNativeTransfer(t, sweepCanonicalTransfer{db: db, asset: asset, block: block,
		txHash: prepared.TxHash, sender: lease.SourceAddress, recipient: sweepTreasuryAddress,
		principalAtomic: principal, feeAtomic: "42000"})
	if linked, err := store.SettleNextCanonicalSweep(t.Context(), sweepSettlementWorker, networks); err != nil ||
		!linked.Linked {
		t.Fatalf("link the second network's transfer = %+v %v", linked, err)
	}
	checkpoint := sweepIDScalar(t, db, `SELECT id FROM chain_sync_checkpoints WHERE blockchain_id = ?`,
		asset.BlockchainID)
	advanceConfirmationCheckpoint(t, db, checkpoint, block.Position+2, block.Position+2)
	confirmSweepThroughRuntime(t, db, asset.BlockchainID)
	return asset.BlockchainID, prepared.ExecutionID
}

// A network the scanner fenced offers no settlement candidate, so its leg, read first, never heads a pass over every
// network: the other network's leg settles.
func TestAFencedNetworkDoesNotHeadTheSettlementQueue(t *testing.T) {
	t.Parallel()
	fixture, prepared, _ := confirmedUnsettledSweep(t)
	second, secondLeg := confirmedSecondNetworkSweep(t, fixture.db)
	if err := fenceSweepNetwork(fixture.db, fixture.checkpoint.ID); err != nil {
		t.Fatal(err)
	}
	store, err := evmsweep.NewExecutionStore(runtimeLogin(t, fixture.db), twoNetworkPolicies(t), fixture.resolver)
	if err != nil {
		t.Fatal(err)
	}
	result, err := store.SettleNextCanonicalSweep(t.Context(), sweepSettlementWorker,
		[]uuid.UUID{fixture.asset.BlockchainID, second})
	if err != nil || !result.Settled || result.ExecutionID != secondLeg {
		t.Fatalf("a pass over both networks = %+v %v, want the second network's leg settled", result, err)
	}
	if status := sweepScalarText(t, fixture.db, `SELECT status FROM evm_sweep_leg_executions WHERE id = ?`,
		prepared.ExecutionID); status != "broadcast" {
		t.Fatalf("the fenced network's leg is %s, want it left broadcast", status)
	}
}

// A transaction that left its confirmed block between the read and the locks is left to the next pass.
func TestASettlementDoesNotSettleATransactionThatLeftItsConfirmedBlock(t *testing.T) {
	t.Parallel()
	for _, change := range []struct {
		name, set string
		block     bool
	}{
		{"moved to another block", `inclusion_block_id = ?, inclusion_position = ?, inclusion_block_hash = ?,
			required_position = ?::bigint + required_confirmation_count - 1`, true},
		{"detected again at its block", `state = 'detected', confirmed_at = NULL,
			current_confirmation_count = 0, remaining_confirmation_count = required_confirmation_count,
			progress_percent = 0`, false},
	} {
		t.Run(change.name, func(t *testing.T) {
			fixture, prepared, transactionID := confirmedUnsettledSweep(t)
			moved := advanceNativeFreshnessReference(t, fixture.nativeObservationFixture, 3)
			args := []any{transactionID}
			if change.block {
				args = []any{moved.ID, moved.Position, *moved.BlockHash, moved.Position, transactionID}
			}
			scanner := fixture.db.Begin()
			if err := scanner.Exec(`SELECT id FROM chain_sync_checkpoints WHERE id = ? FOR UPDATE`,
				fixture.checkpoint.ID).Error; err != nil {
				t.Fatal(err)
			}
			if err := scanner.Exec(`UPDATE chain_transactions SET `+change.set+`, updated_at = clock_timestamp()
				WHERE id = ?`, args...).Error; err != nil {
				scanner.Rollback()
				t.Fatalf("change the transaction: %v", err)
			}
			outcome, settled := settleConcurrently(t, fixture)
			if !waitForLockWaiters(t, fixture.db, 1, settled) {
				scanner.Rollback()
				t.Fatalf("the settlement never waited on the scanner: %+v", <-outcome)
			}
			if err := scanner.Commit().Error; err != nil {
				t.Fatal(err)
			}
			got := <-outcome
			leg := readRaceLeg(t, fixture, prepared.ExecutionID, transactionID)
			if got.err != nil || got.result.Settled || leg.Execution != "broadcast" || leg.Settlements != 0 {
				t.Fatalf("settlement %+v %v, leg %+v: want the transaction left to the next pass",
					got.result, got.err, leg)
			}
			if !change.block {
				return
			}
			if next, err := settleSweepOnce(t, fixture); err != nil || !next.Settled {
				t.Fatalf("the next pass = %+v %v, want it settled at the transaction's new block", next, err)
			}
		})
	}
}
