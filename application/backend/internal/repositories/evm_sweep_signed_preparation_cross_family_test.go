package repositories_test

import (
	"errors"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const crossFamilyNonceLaneConstraint = "uq_evm_outbound_nonce_lane_one_nonterminal"

type crossFamilyAllocatedNonce struct {
	Nonce string `gorm:"column:nonce"`
	Fence int64  `gorm:"column:allocation_fencing_token"`
}

type crossFamilyAllocationResult struct {
	family         string
	row            crossFamilyAllocatedNonce
	err            error
	transactionErr error
}

func TestEVMSweepSignedPreparationRejectsCrossFamilyNonceLane(t *testing.T) {
	fixture := newPreparedNativeFixture(t)
	state := createCrossFamilyNonceState(t, fixture, "0")

	const withdrawalOwner = "withdrawal-signer-1"
	withdrawal := createOutboundWithdrawal(
		t, fixture.db, fixture.asset, fixture.asset.NativeAssetID, "1",
	)
	withdrawalFence := claimOutboundWithdrawal(
		t, fixture.db, withdrawal.ID, withdrawalOwner,
	)
	withdrawalAllocationID := uuid.New()
	var withdrawalAllocation crossFamilyAllocatedNonce
	testutil.WithPostgresRole(
		t, fixture.db, testutil.PostgresRuntimeRole,
		func(runtime *gorm.DB) {
			var err error
			withdrawalAllocation, err = insertCrossFamilyWithdrawalAllocation(
				runtime, fixture, state.ID, withdrawalAllocationID,
				withdrawal.ID, withdrawalFence, withdrawalOwner,
			)
			if err != nil {
				t.Fatalf("seed withdrawal nonce allocation on deposit address: %v", err)
			}
		},
	)
	if withdrawalAllocation.Nonce != "0" || withdrawalAllocation.Fence != 1 {
		t.Fatalf(
			"withdrawal allocation nonce/fence = %s/%d, want 0/1",
			withdrawalAllocation.Nonce,
			withdrawalAllocation.Fence,
		)
	}

	_, err := fixture.store.PrepareSignedAttempt(
		t.Context(), fixture.lease,
		nativeNonceObservation(t, fixture.db, fixture.lease, 1),
	)
	if !errors.Is(err, evmsweep.ErrExecutionLaneBusy) {
		t.Fatalf("PrepareSignedAttempt() error = %v, want ErrExecutionLaneBusy", err)
	}
	assertNoCrossFamilySweepEvidence(t, fixture.db)

	testutil.WithPostgresRole(
		t, fixture.db, testutil.PostgresSweepWriter,
		func(writer *gorm.DB) {
			_, err = insertCrossFamilySweepAllocation(
				writer, fixture, state.ID, uuid.New(),
			)
		},
	)
	requireCrossFamilyNonceLaneError(t, err)
	assertCrossFamilyNonceCursor(t, fixture.db, state.ID, "1", 1)
}

func TestEVMSweepSignedPreparationBlocksWithdrawalAfterSweepNonceAllocation(t *testing.T) {
	fixture := newPreparedNativeFixture(t)
	state := createCrossFamilyNonceState(t, fixture, "5")
	sweepAllocationID := uuid.New()

	var sweepAllocation crossFamilyAllocatedNonce
	testutil.WithPostgresRole(
		t, fixture.db, testutil.PostgresSweepWriter,
		func(writer *gorm.DB) {
			var err error
			sweepAllocation, err = insertCrossFamilySweepAllocation(
				writer, fixture, state.ID, sweepAllocationID,
			)
			if err != nil {
				t.Fatalf("seed sweep nonce allocation: %v", err)
			}
		},
	)
	if sweepAllocation.Nonce != "5" || sweepAllocation.Fence != 1 {
		t.Fatalf(
			"sweep allocation nonce/fence = %s/%d, want 5/1",
			sweepAllocation.Nonce,
			sweepAllocation.Fence,
		)
	}

	const withdrawalOwner = "withdrawal-signer-2"
	withdrawal := createOutboundWithdrawal(
		t, fixture.db, fixture.asset, fixture.asset.NativeAssetID, "1",
	)
	withdrawalFence := claimOutboundWithdrawal(
		t, fixture.db, withdrawal.ID, withdrawalOwner,
	)
	testutil.WithPostgresRole(
		t, fixture.db, testutil.PostgresRuntimeRole,
		func(runtime *gorm.DB) {
			_, err := insertCrossFamilyWithdrawalAllocation(
				runtime, fixture, state.ID, uuid.New(),
				withdrawal.ID, withdrawalFence, withdrawalOwner,
			)
			requireCrossFamilyNonceLaneError(t, err)
		},
	)

	assertCrossFamilyNonceCursor(t, fixture.db, state.ID, "6", 1)
	assertCrossFamilyAllocationCounts(t, fixture.db, 0, 1)
}

func TestEVMCrossFamilyNonceAllocatorsSerializeAcrossProductionRoles(t *testing.T) {
	fixture := newPreparedNativeFixture(t)
	state := createCrossFamilyNonceState(t, fixture, "11")

	const withdrawalOwner = "withdrawal-race-signer"
	withdrawal := createOutboundWithdrawal(
		t, fixture.db, fixture.asset, fixture.asset.NativeAssetID, "1",
	)
	withdrawalFence := claimOutboundWithdrawal(
		t, fixture.db, withdrawal.ID, withdrawalOwner,
	)
	withdrawalAllocationID := uuid.New()
	sweepAllocationID := uuid.New()

	blocker := fixture.db.Begin()
	if blocker.Error != nil {
		t.Fatalf("begin shared nonce-state blocker: %v", blocker.Error)
	}
	defer blocker.Rollback()
	var lockedState struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := blocker.Raw(`
		SELECT id
		  FROM evm_account_nonce_states
		 WHERE id = ?
		 FOR UPDATE
	`, state.ID).Scan(&lockedState).Error; err != nil {
		t.Fatalf("lock shared nonce state: %v", err)
	}
	if lockedState.ID != state.ID {
		t.Fatalf("locked nonce state = %s, want %s", lockedState.ID, state.ID)
	}

	results := make(chan crossFamilyAllocationResult, 2)
	testutil.WithPostgresRole(
		t, fixture.db, testutil.PostgresRuntimeRole,
		func(runtime *gorm.DB) {
			testutil.WithPostgresRole(
				t, fixture.db, testutil.PostgresSweepWriter,
				func(writer *gorm.DB) {
					runtimeTx := beginCrossFamilyAllocatorTransaction(t, runtime)
					writerTx := beginCrossFamilyAllocatorTransaction(t, writer)
					runtimePID := crossFamilyBackendPID(t, runtimeTx)
					writerPID := crossFamilyBackendPID(t, writerTx)
					start := make(chan struct{})

					go func() {
						<-start
						row, err := insertCrossFamilyWithdrawalAllocation(
							runtimeTx, fixture, state.ID, withdrawalAllocationID,
							withdrawal.ID, withdrawalFence, withdrawalOwner,
						)
						results <- crossFamilyAllocationResult{
							family:         "withdrawal",
							row:            row,
							err:            err,
							transactionErr: finishCrossFamilyAllocatorTransaction(runtimeTx, err),
						}
					}()
					go func() {
						<-start
						row, err := insertCrossFamilySweepAllocation(
							writerTx, fixture, state.ID, sweepAllocationID,
						)
						results <- crossFamilyAllocationResult{
							family:         "sweep",
							row:            row,
							err:            err,
							transactionErr: finishCrossFamilyAllocatorTransaction(writerTx, err),
						}
					}()

					close(start)
					waitForCrossFamilyPostgresLock(t, fixture.db, runtimePID)
					waitForCrossFamilyPostgresLock(t, fixture.db, writerPID)
					if err := blocker.Commit().Error; err != nil {
						t.Fatalf("release shared nonce-state blocker: %v", err)
					}

					first := receiveCrossFamilyAllocationResult(t, results)
					second := receiveCrossFamilyAllocationResult(t, results)
					assertOneCrossFamilyAllocationWinner(t, first, second)
				},
			)
		},
	)

	assertCrossFamilyNonceCursor(t, fixture.db, state.ID, "12", 1)
	assertOneCrossFamilyAllocationPersisted(t, fixture.db)
}

func createCrossFamilyNonceState(
	t *testing.T,
	fixture preparedFixture,
	nextNonce string,
) models.EVMAccountNonceState {
	t.Helper()
	nonce := ledger.MustParseExactAmount(nextNonce)
	state := models.EVMAccountNonceState{
		ID:                   uuid.New(),
		BlockchainID:         fixture.asset.BlockchainID,
		Address:              fixture.lease.SourceAddress,
		NextNonce:            nonce,
		ObservedPendingNonce: nonce,
		ObservedAt:           time.Now().UTC(),
		Metadata: datatypes.JSON(
			[]byte(`{"provider_id":"cross-family-nonce-test"}`),
		),
	}
	if err := fixture.db.Omit(clause.Associations).Create(&state).Error; err != nil {
		t.Fatalf("seed shared nonce cursor: %v", err)
	}
	return state
}

func insertCrossFamilyWithdrawalAllocation(
	db *gorm.DB,
	fixture preparedFixture,
	stateID, allocationID, withdrawalID uuid.UUID,
	withdrawalFence int64,
	owner string,
) (crossFamilyAllocatedNonce, error) {
	var allocated crossFamilyAllocatedNonce
	result := db.Raw(`
		/* cross-family-withdrawal-allocation */
		INSERT INTO evm_nonce_allocations (
			id, nonce_state_id, blockchain_id, address, withdrawal_id,
			generation, nonce, allocation_fencing_token,
			withdrawal_fencing_token, allocated_by, status, metadata
		) VALUES (
			?, ?, ?, ?, ?, 1, 0, 1, ?, ?, 'allocated',
			'{"source":"cross_family_nonce_test"}'::jsonb
		)
		RETURNING nonce::text AS nonce, allocation_fencing_token
	`, allocationID, stateID, fixture.asset.BlockchainID,
		fixture.lease.SourceAddress, withdrawalID, withdrawalFence, owner).
		Scan(&allocated)
	return allocated, result.Error
}

func insertCrossFamilySweepAllocation(
	db *gorm.DB,
	fixture preparedFixture,
	stateID, allocationID uuid.UUID,
) (crossFamilyAllocatedNonce, error) {
	var allocated crossFamilyAllocatedNonce
	result := db.Raw(`
		/* cross-family-sweep-allocation */
		INSERT INTO evm_sweep_nonce_allocations (
			id, nonce_state_id, blockchain_id, address,
			evm_sweep_leg_execution_id, execution_fencing_token,
			generation, allocated_by, status, metadata
		) VALUES (
			?, ?, ?, ?, ?, ?, 1, ?, 'allocated',
			'{"source":"cross_family_nonce_test"}'::jsonb
		)
		RETURNING nonce::text AS nonce, allocation_fencing_token
	`, allocationID, stateID, fixture.asset.BlockchainID,
		fixture.lease.SourceAddress, fixture.lease.ExecutionID,
		fixture.lease.FencingToken, fixture.owner).Scan(&allocated)
	return allocated, result.Error
}

func requireCrossFamilyNonceLaneError(t *testing.T, err error) {
	t.Helper()
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) ||
		postgresError.Code != "23505" ||
		postgresError.ConstraintName != crossFamilyNonceLaneConstraint {
		t.Fatalf(
			"cross-family nonce lane error = %#v, want 23505/%s",
			err,
			crossFamilyNonceLaneConstraint,
		)
	}
}

func assertNoCrossFamilySweepEvidence(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, table := range []string{
		"evm_sweep_nonce_allocations",
		"evm_sweep_signed_transaction_intents",
		"evm_sweep_broadcast_attempts",
	} {
		var count int64
		if err := db.Raw(`SELECT count(*) FROM ` + table).Scan(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("%s = %d, want 0", table, count)
		}
	}
}

func assertCrossFamilyNonceCursor(
	t *testing.T,
	db *gorm.DB,
	stateID uuid.UUID,
	wantNext string,
	wantVersion int64,
) {
	t.Helper()
	var cursor struct {
		NextNonce string `gorm:"column:next_nonce"`
		Version   int64  `gorm:"column:version"`
	}
	if err := db.Raw(`
		SELECT next_nonce::text AS next_nonce, version
		  FROM evm_account_nonce_states
		 WHERE id = ?
	`, stateID).Scan(&cursor).Error; err != nil {
		t.Fatal(err)
	}
	if cursor.NextNonce != wantNext || cursor.Version != wantVersion {
		t.Fatalf(
			"nonce cursor next/version = %s/%d, want %s/%d",
			cursor.NextNonce,
			cursor.Version,
			wantNext,
			wantVersion,
		)
	}
}

func assertCrossFamilyAllocationCounts(
	t *testing.T,
	db *gorm.DB,
	wantWithdrawal, wantSweep int64,
) {
	t.Helper()
	var withdrawalCount, sweepCount int64
	if err := db.Raw(`SELECT count(*) FROM evm_nonce_allocations`).
		Scan(&withdrawalCount).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Raw(`SELECT count(*) FROM evm_sweep_nonce_allocations`).
		Scan(&sweepCount).Error; err != nil {
		t.Fatal(err)
	}
	if withdrawalCount != wantWithdrawal || sweepCount != wantSweep {
		t.Fatalf(
			"withdrawal/sweep allocation counts = %d/%d, want %d/%d",
			withdrawalCount,
			sweepCount,
			wantWithdrawal,
			wantSweep,
		)
	}
}

func assertOneCrossFamilyAllocationPersisted(t *testing.T, db *gorm.DB) {
	t.Helper()
	var withdrawalCount, sweepCount int64
	if err := db.Raw(`SELECT count(*) FROM evm_nonce_allocations`).
		Scan(&withdrawalCount).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Raw(`SELECT count(*) FROM evm_sweep_nonce_allocations`).
		Scan(&sweepCount).Error; err != nil {
		t.Fatal(err)
	}
	if withdrawalCount+sweepCount != 1 {
		t.Fatalf(
			"cross-family allocation counts = withdrawal:%d sweep:%d, want total 1",
			withdrawalCount,
			sweepCount,
		)
	}
}

func crossFamilyBackendPID(t *testing.T, db *gorm.DB) int {
	t.Helper()
	var pid int
	if err := db.Raw(`SELECT pg_backend_pid()`).Scan(&pid).Error; err != nil {
		t.Fatalf("read cross-family allocator backend PID: %v", err)
	}
	if pid <= 0 {
		t.Fatalf("cross-family allocator backend PID = %d", pid)
	}
	return pid
}

func waitForCrossFamilyPostgresLock(t *testing.T, db *gorm.DB, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		if err := db.Raw(`
			SELECT EXISTS (
				SELECT 1
				  FROM pg_locks
				 WHERE pid = ? AND NOT granted
			)
		`, pid).Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("backend %d did not wait on a lock", pid)
}

func beginCrossFamilyAllocatorTransaction(t *testing.T, db *gorm.DB) *gorm.DB {
	t.Helper()
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatalf("begin cross-family allocator transaction: %v", tx.Error)
	}
	setCrossFamilyRaceTimeouts(t, tx)
	return tx
}

func finishCrossFamilyAllocatorTransaction(tx *gorm.DB, insertErr error) error {
	if insertErr != nil {
		return tx.Rollback().Error
	}
	return tx.Commit().Error
}

func setCrossFamilyRaceTimeouts(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.Exec(`SET lock_timeout = '10s'`).Error; err != nil {
		t.Fatalf("set cross-family lock timeout: %v", err)
	}
	if err := db.Exec(`SET statement_timeout = '15s'`).Error; err != nil {
		t.Fatalf("set cross-family statement timeout: %v", err)
	}
}

func receiveCrossFamilyAllocationResult(
	t *testing.T,
	results <-chan crossFamilyAllocationResult,
) crossFamilyAllocationResult {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(20 * time.Second):
		t.Fatal("cross-family nonce allocation race did not finish")
		return crossFamilyAllocationResult{}
	}
}

func assertOneCrossFamilyAllocationWinner(
	t *testing.T,
	first, second crossFamilyAllocationResult,
) {
	t.Helper()
	results := []crossFamilyAllocationResult{first, second}
	var winner, loser *crossFamilyAllocationResult
	for index := range results {
		result := &results[index]
		if result.transactionErr != nil {
			t.Fatalf(
				"%s allocator transaction completion: %v",
				result.family,
				result.transactionErr,
			)
		}
		if result.err == nil {
			if winner != nil {
				t.Fatalf(
					"both cross-family allocators succeeded: %s and %s",
					winner.family,
					result.family,
				)
			}
			winner = result
			continue
		}
		if loser != nil {
			t.Fatalf(
				"both cross-family allocators failed: %s=%v, %s=%v",
				loser.family,
				loser.err,
				result.family,
				result.err,
			)
		}
		loser = result
	}
	if winner == nil || loser == nil {
		t.Fatalf("cross-family race results = %#v", results)
	}
	if winner.row.Nonce != "11" || winner.row.Fence != 1 {
		t.Fatalf(
			"%s winner nonce/fence = %s/%d, want 11/1",
			winner.family,
			winner.row.Nonce,
			winner.row.Fence,
		)
	}
	requireCrossFamilyNonceLaneError(t, loser.err)
}
