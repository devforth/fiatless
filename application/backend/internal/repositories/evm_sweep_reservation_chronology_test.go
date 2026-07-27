package repositories_test

import (
	"testing"
	"time"

	"gorm.io/gorm"
)

func TestEVMSweepReservationMigration25RejectsReleaseAfterSessionCancellation(t *testing.T) {
	fixture := newMigration25NativeFixture(t, "1")
	if err := reserveMigration25(
		fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
	); err != nil {
		t.Fatal(err)
	}

	cancelledAt := time.Now().UTC().Truncate(time.Microsecond)
	releasedAt := cancelledAt.Add(time.Second)
	err := fixture.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			UPDATE evm_sweep_sessions
			   SET status = 'cancelled', cancelled_by = 'chronology-test',
			       cancel_reason_code = 'cancelled_before_sign',
			       cancelled_at = ?, updated_at = ?
			 WHERE id = ?
		`, cancelledAt, cancelledAt, fixture.item.SessionID).Error; err != nil {
			return err
		}
		if err := updateMigration25Item(tx, fixture.item.ID, "cancelled"); err != nil {
			return err
		}
		if err := tx.Exec(`
			UPDATE evm_sweep_fee_reservations
			   SET status = 'released', release_reason_code = 'session_cancelled',
			       released_by = 'chronology-test',
			       terminal_at = ?, updated_at = ?
			 WHERE id = ?
		`, releasedAt, releasedAt, fixture.reservation.ID).Error; err != nil {
			return err
		}
		return tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error
	})
	requireMigration25Code(t, err, "23514", "release after session cancellation")
}
