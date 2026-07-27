package repositories_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type sweepCancellationState struct {
	ExecutionStatus       string     `gorm:"column:execution_status"`
	ExecutionOwner        *string    `gorm:"column:execution_owner"`
	ExecutionAcquiredAt   *time.Time `gorm:"column:execution_acquired_at"`
	ExecutionExpiresAt    *time.Time `gorm:"column:execution_expires_at"`
	ExecutionCancelledBy  *string    `gorm:"column:execution_cancelled_by"`
	ExecutionCancelReason *string    `gorm:"column:execution_cancel_reason"`
	ExecutionCancelledAt  *time.Time `gorm:"column:execution_cancelled_at"`
	SessionStatus         string     `gorm:"column:session_status"`
	SessionCancelledAt    *time.Time `gorm:"column:session_cancelled_at"`
	ItemStatus            string     `gorm:"column:item_status"`
	ReservationStatus     string     `gorm:"column:reservation_status"`
	ReservationReleasedBy *string    `gorm:"column:reservation_released_by"`
	ReservationTerminalAt *time.Time `gorm:"column:reservation_terminal_at"`
}

func TestEVMSweepCancelBeforeSignCancelsClaimedUnsignedExecution(t *testing.T) {
	fixture := newPreparedNativeFixture(t)
	cancellationStore := fixture.migration25NativeFixture.store

	cancellation, replayed, err := cancellationStore.CancelBeforeSign(
		t.Context(), fixture.item.SessionID, " cancellation-worker ",
	)
	if err != nil || replayed ||
		cancellation.SessionID != fixture.item.SessionID ||
		cancellation.CancelledBy != "cancellation-worker" ||
		cancellation.CancelReasonCode != "cancelled_before_sign" ||
		cancellation.CancelledAt.IsZero() {
		t.Fatalf("cancel claimed unsigned execution = %+v replayed=%t err=%v",
			cancellation, replayed, err)
	}

	state := loadSweepCancellationState(t, fixture.db, fixture.lease.ExecutionID)
	if state.ExecutionStatus != "cancelled" ||
		state.ExecutionOwner != nil ||
		state.ExecutionAcquiredAt != nil ||
		state.ExecutionExpiresAt != nil ||
		state.ExecutionCancelledBy == nil ||
		*state.ExecutionCancelledBy != cancellation.CancelledBy ||
		state.ExecutionCancelReason == nil ||
		*state.ExecutionCancelReason != cancellation.CancelReasonCode ||
		state.ExecutionCancelledAt == nil ||
		state.SessionStatus != "cancelled" ||
		state.SessionCancelledAt == nil ||
		state.ItemStatus != "cancelled" ||
		state.ReservationStatus != "released" ||
		state.ReservationReleasedBy == nil ||
		*state.ReservationReleasedBy != cancellation.CancelledBy ||
		state.ReservationTerminalAt == nil {
		t.Fatalf("cancelled unsigned execution state = %+v", state)
	}
	if state.ExecutionCancelledAt.After(*state.ReservationTerminalAt) ||
		state.ReservationTerminalAt.After(*state.SessionCancelledAt) ||
		!state.SessionCancelledAt.Equal(cancellation.CancelledAt) {
		t.Fatalf("cancellation chronology = execution:%v reservation:%v session:%v result:%v",
			state.ExecutionCancelledAt, state.ReservationTerminalAt,
			state.SessionCancelledAt, cancellation.CancelledAt)
	}
	if count := countSweepExecutionEvidence(
		t, fixture.db, fixture.lease.ExecutionID,
	); count != 0 {
		t.Fatalf("unsigned cancellation evidence rows = %d, want 0", count)
	}

	if _, err := fixture.store.PrepareSignedAttempt(
		t.Context(), fixture.lease,
		nativeNonceObservation(t, fixture.db, fixture.lease, 0),
	); !errors.Is(err, evmsweep.ErrExecutionLeaseLost) {
		t.Fatalf("prepare cancelled lease error = %v, want ErrExecutionLeaseLost", err)
	}
	if fixture.resolver.calls != 0 {
		t.Fatalf("cancelled lease resolved signer %d times", fixture.resolver.calls)
	}

	replayedCancellation, replayed, err := cancellationStore.CancelBeforeSign(
		t.Context(), fixture.item.SessionID, "cancellation-worker",
	)
	if err != nil || !replayed || replayedCancellation != cancellation {
		t.Fatalf("replay unsigned execution cancellation = %+v replayed=%t err=%v",
			replayedCancellation, replayed, err)
	}
	if _, replayed, err = cancellationStore.CancelBeforeSign(
		t.Context(), fixture.item.SessionID, "different-worker",
	); !errors.Is(err, evmsweep.ErrCancellationConflict) || replayed {
		t.Fatalf("conflicting cancellation replay = replayed=%t err=%v", replayed, err)
	}
}

func TestEVMSweepCancelBeforeSignRejectsPreparedEvidence(t *testing.T) {
	fixture := newPreparedNativeFixture(t)
	if _, err := fixture.store.PrepareSignedAttempt(
		t.Context(), fixture.lease,
		nativeNonceObservation(t, fixture.db, fixture.lease, 0),
	); err != nil {
		t.Fatalf("prepare signed attempt: %v", err)
	}

	if _, replayed, err := fixture.migration25NativeFixture.store.CancelBeforeSign(
		t.Context(), fixture.item.SessionID, "too-late-canceller",
	); !errors.Is(err, evmsweep.ErrCancellationConflict) || replayed {
		t.Fatalf("cancel prepared evidence = replayed=%t err=%v", replayed, err)
	}

	state := loadSweepCancellationState(t, fixture.db, fixture.lease.ExecutionID)
	if state.ExecutionStatus != "signing" ||
		state.ExecutionOwner == nil ||
		*state.ExecutionOwner != fixture.lease.Owner ||
		state.SessionStatus != "planned" ||
		state.SessionCancelledAt != nil ||
		state.ItemStatus != "reserved" ||
		state.ReservationStatus != "active" ||
		state.ReservationTerminalAt != nil {
		t.Fatalf("prepared cancellation rollback state = %+v", state)
	}
	if count := countSweepExecutionEvidence(
		t, fixture.db, fixture.lease.ExecutionID,
	); count != 3 {
		t.Fatalf("prepared cancellation evidence rows = %d, want 3", count)
	}
}

func TestEVMSweepCancelBeforeSignRejectsTerminalExecution(t *testing.T) {
	fixture := newPreparedNativeFixture(t)
	if err := fixture.db.Exec(`
		UPDATE evm_sweep_leg_executions
		   SET status = 'failed',
		       lease_owner = NULL,
		       lease_acquired_at = NULL,
		       lease_expires_at = NULL,
		       failure_code = 'pre_sign_failure',
		       updated_at = clock_timestamp()
		 WHERE id = ?
	`, fixture.lease.ExecutionID).Error; err != nil {
		t.Fatalf("terminalize unsigned execution: %v", err)
	}

	if _, replayed, err := fixture.migration25NativeFixture.store.CancelBeforeSign(
		t.Context(), fixture.item.SessionID, "terminal-execution-canceller",
	); !errors.Is(err, evmsweep.ErrCancellationConflict) || replayed {
		t.Fatalf("cancel terminal execution = replayed=%t err=%v", replayed, err)
	}
	state := loadSweepCancellationState(t, fixture.db, fixture.lease.ExecutionID)
	if state.ExecutionStatus != "failed" ||
		state.SessionStatus != "planned" ||
		state.ItemStatus != "reserved" ||
		state.ReservationStatus != "active" {
		t.Fatalf("terminal cancellation rollback state = %+v", state)
	}
}

func TestEVMSweepCancellationWinsWhileSignerResolutionIsInFlight(t *testing.T) {
	fixture := newPreparedNativeFixture(t)
	resolved, err := evmsweep.NewResolvedSourceSigner(
		fixture.resolver.signer,
		"local://fiatless-test/evm/sweep",
		"version-1",
	)
	if err != nil {
		t.Fatal(err)
	}
	resolver := &blockingCancellationResolver{
		signer:  resolved,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	executionStore, err := evmsweep.NewExecutionStore(
		fixture.db, sweepPolicySet(t, fixture.asset), resolver,
	)
	if err != nil {
		t.Fatal(err)
	}

	observation := nativeNonceObservation(t, fixture.db, fixture.lease, 0)
	result := make(chan error, 1)
	go func() {
		_, err := executionStore.PrepareSignedAttempt(
			context.Background(), fixture.lease, observation,
		)
		result <- err
	}()
	select {
	case <-resolver.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("PrepareSignedAttempt did not enter signer resolution")
	}

	if _, replayed, err := fixture.migration25NativeFixture.store.CancelBeforeSign(
		t.Context(), fixture.item.SessionID, "race-canceller",
	); err != nil || replayed {
		t.Fatalf("cancel during signer resolution = replayed=%t err=%v", replayed, err)
	}
	close(resolver.release)

	select {
	case err := <-result:
		if !errors.Is(err, evmsweep.ErrExecutionLeaseLost) {
			t.Fatalf("prepare after cancellation error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("PrepareSignedAttempt did not finish after cancellation")
	}
	if resolver.calls.Load() != 1 {
		t.Fatalf("resolver calls = %d, want 1", resolver.calls.Load())
	}
	state := loadSweepCancellationState(t, fixture.db, fixture.lease.ExecutionID)
	if state.ExecutionStatus != "cancelled" ||
		state.SessionStatus != "cancelled" ||
		state.ItemStatus != "cancelled" ||
		state.ReservationStatus != "released" {
		t.Fatalf("cancellation race state = %+v", state)
	}
	if count := countSweepExecutionEvidence(
		t, fixture.db, fixture.lease.ExecutionID,
	); count != 0 {
		t.Fatalf("cancellation race evidence rows = %d, want 0", count)
	}
}

func TestEVMSweepCancellationPreventsLaterPreparationClaim(t *testing.T) {
	fixture := newMigration25NativeFixture(t, "1")
	if err := reserveMigration25(
		fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
	); err != nil {
		t.Fatalf("reserve native sweep item: %v", err)
	}
	resolver := &preparationResolver{
		signer: sweepFixtureSignerForWallet(t, fixture.db, *fixture.wallet.WalletID),
	}
	executionStore, err := evmsweep.NewExecutionStore(
		fixture.db, sweepPolicySet(t, fixture.asset), resolver,
	)
	if err != nil {
		t.Fatal(err)
	}

	if _, replayed, err := fixture.store.CancelBeforeSign(
		t.Context(), fixture.item.SessionID, "claim-race-canceller",
	); err != nil || replayed {
		t.Fatalf("cancel before claim = replayed=%t err=%v", replayed, err)
	}
	if _, err := executionStore.ClaimPreparation(
		t.Context(), "late-claim-worker", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	); !errors.Is(err, evmsweep.ErrNoPreparation) {
		t.Fatalf("claim after cancellation error = %v, want ErrNoPreparation", err)
	}
	var executions int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM evm_sweep_leg_executions WHERE session_id = ?
	`, fixture.item.SessionID).Scan(&executions).Error; err != nil {
		t.Fatal(err)
	}
	if executions != 0 || resolver.calls != 0 {
		t.Fatalf("late claim created executions=%d resolver calls=%d",
			executions, resolver.calls)
	}
}

func TestEVMSweepDatabaseRejectsParentCancellationAfterSigning(t *testing.T) {
	fixture := newPreparedNativeFixture(t)
	if _, err := fixture.store.PrepareSignedAttempt(
		t.Context(), fixture.lease,
		nativeNonceObservation(t, fixture.db, fixture.lease, 0),
	); err != nil {
		t.Fatalf("prepare signed attempt: %v", err)
	}

	var cancellationErr error
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresSweepWriter,
		func(writer *gorm.DB) {
			cancellationErr = writer.Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec(`
					UPDATE evm_sweep_fee_reservations
					   SET status = 'released',
					       release_reason_code = 'session_cancelled',
					       released_by = 'direct-writer',
					       terminal_at = clock_timestamp(),
					       updated_at = clock_timestamp()
					 WHERE id = ?
				`, fixture.reservation.ID).Error; err != nil {
					return err
				}
				if err := tx.Exec(`
					UPDATE evm_sweep_items
					   SET status = 'cancelled', updated_at = clock_timestamp()
					 WHERE id = ?
				`, fixture.item.ID).Error; err != nil {
					return err
				}
				return tx.Exec(`
					WITH db_time AS MATERIALIZED (
						SELECT clock_timestamp() AS now
					)
					UPDATE evm_sweep_sessions AS session
					   SET status = 'cancelled',
					       cancelled_by = 'direct-writer',
					       cancel_reason_code = 'cancelled_before_sign',
					       cancelled_at = db_time.now,
					       lease_owner = NULL,
					       lease_acquired_at = NULL,
					       lease_expires_at = NULL,
					       updated_at = db_time.now
					  FROM db_time
					 WHERE session.id = ?
				`, fixture.item.SessionID).Error
			})
		})
	if cancellationErr == nil ||
		(postgresCode(cancellationErr) != "23514" &&
			postgresCode(cancellationErr) != "55000") {
		t.Fatalf("direct signed-parent cancellation error = %v", cancellationErr)
	}

	state := loadSweepCancellationState(t, fixture.db, fixture.lease.ExecutionID)
	if state.ExecutionStatus != "signing" ||
		state.SessionStatus != "planned" ||
		state.ItemStatus != "reserved" ||
		state.ReservationStatus != "active" {
		t.Fatalf("direct cancellation rollback state = %+v", state)
	}
}

type blockingCancellationResolver struct {
	signer  evmsweep.ResolvedSourceSigner
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (resolver *blockingCancellationResolver) ResolveSourceSigner(
	_ context.Context,
	_ evmsweep.SourceSignerIdentity,
) (evmsweep.ResolvedSourceSigner, error) {
	resolver.calls.Add(1)
	close(resolver.entered)
	<-resolver.release
	return resolver.signer, nil
}

func loadSweepCancellationState(
	t *testing.T,
	db *gorm.DB,
	executionID uuid.UUID,
) sweepCancellationState {
	t.Helper()
	var state sweepCancellationState
	result := db.Raw(`
		SELECT execution.status AS execution_status,
		       execution.lease_owner AS execution_owner,
		       execution.lease_acquired_at AS execution_acquired_at,
		       execution.lease_expires_at AS execution_expires_at,
		       execution.cancelled_by AS execution_cancelled_by,
		       execution.cancel_reason_code AS execution_cancel_reason,
		       execution.cancelled_at AS execution_cancelled_at,
		       session.status AS session_status,
		       session.cancelled_at AS session_cancelled_at,
		       item.status AS item_status,
		       reservation.status AS reservation_status,
		       reservation.released_by AS reservation_released_by,
		       reservation.terminal_at AS reservation_terminal_at
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_items AS item ON item.id = execution.evm_sweep_item_id
		  JOIN evm_sweep_sessions AS session ON session.id = execution.session_id
		  JOIN evm_sweep_fee_reservations AS reservation
		    ON reservation.id = execution.fee_reservation_id
		 WHERE execution.id = ?
	`, executionID).Scan(&state)
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("load EVM sweep cancellation state: rows=%d err=%v",
			result.RowsAffected, result.Error)
	}
	return state
}

func countSweepExecutionEvidence(
	t *testing.T,
	db *gorm.DB,
	executionID uuid.UUID,
) int64 {
	t.Helper()
	var count int64
	if err := db.Raw(`
		SELECT
		    (SELECT count(*) FROM evm_sweep_nonce_allocations
		      WHERE evm_sweep_leg_execution_id = ?) +
		    (SELECT count(*) FROM evm_sweep_signed_transaction_intents
		      WHERE evm_sweep_leg_execution_id = ?) +
		    (SELECT count(*) FROM evm_sweep_broadcast_attempts
		      WHERE evm_sweep_leg_execution_id = ?) +
		    (SELECT count(*) FROM evm_sweep_reconciliation_cases
		      WHERE evm_sweep_leg_execution_id = ?)
	`, executionID, executionID, executionID, executionID).Scan(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}
