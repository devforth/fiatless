package repositories

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A credit that waits, or waited, for the shop's answer.
type HeldPaymentRecord struct {
	ID     uuid.UUID
	Status string
}

var errHeldPaymentNotConfirmed = &ConflictError{Code: "payment_not_confirmed",
	Message: "a chain reorganisation took the payment: credit nothing, and answer once transaction.confirmed names it again"}

// ReleaseHeldPayment ends the wait, so the money is swept as any other. The same answer again changes nothing. While the
// payment is off the chain, or confirms again, there is no money to accept and it goes on waiting.
func (s *SQLExternalAPIStore) ReleaseHeldPayment(
	ctx context.Context, id uuid.UUID, keyID string,
) (HeldPaymentRecord, error) {
	var held HeldPaymentRecord
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// A second answer waits here for the first, then finds nothing left to change.
		released := tx.Exec(`
			UPDATE payment_holds AS hold SET status = 'released', answered_at = CURRENT_TIMESTAMP
			  FROM chain_transactions AS payment
			 WHERE hold.id = ? AND hold.status = 'waiting'
			   AND payment.id = hold.chain_transaction_id AND payment.state = 'confirmed'`, id)
		if released.Error != nil {
			return released.Error
		}
		if released.RowsAffected == 1 {
			if err := RecordOperatorAudit(tx, "operator:"+keyID, "held_payment.release", "held_payment", id.String(),
				map[string]any{"status": "waiting"}, map[string]any{"status": "released"}); err != nil {
				return err
			}
		}
		if err := tx.Raw(`SELECT id, status FROM payment_holds WHERE id = ?`, id).Scan(&held).Error; err != nil {
			return err
		}
		if held.Status == "waiting" {
			return errHeldPaymentNotConfirmed
		}
		return nil
	})
	if err != nil {
		return HeldPaymentRecord{}, fmt.Errorf("release a held payment: %w", err)
	}
	if held.ID == uuid.Nil {
		return HeldPaymentRecord{}, fmt.Errorf("release a held payment: %w", ErrExternalAPINotFound)
	}
	return held, nil
}
