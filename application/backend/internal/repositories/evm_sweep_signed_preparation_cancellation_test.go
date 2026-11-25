package repositories_test

import (
	"testing"
	"time"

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

func TestEVMSweepDatabaseRejectsParentCancellationAfterSigning(t *testing.T) {
	t.Parallel()
	fixture := newPreparedNativeFixture(t)
	if _, err := fixture.store.PrepareSignedAttempt(
		t.Context(), fixture.lease,
		nativeNonceObservation(t, fixture.db, fixture.lease, 0),
	); err != nil {
		t.Fatalf("prepare signed attempt: %v", err)
	}

	var cancellationErr error
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole,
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
