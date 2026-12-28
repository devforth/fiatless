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

// ReleaseHeldPayment ends the wait, so the money is swept as any other. The same answer again changes nothing.
func (s *SQLExternalAPIStore) ReleaseHeldPayment(ctx context.Context, id uuid.UUID) (HeldPaymentRecord, error) {
	var held HeldPaymentRecord
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// A second answer waits here for the first, then finds nothing left to change.
		if err := tx.Exec(`UPDATE payment_holds SET status = 'released', answered_at = CURRENT_TIMESTAMP
			WHERE id = ? AND status = 'waiting'`, id).Error; err != nil {
			return err
		}
		return tx.Raw(`SELECT id, status FROM payment_holds WHERE id = ?`, id).Scan(&held).Error
	})
	if err != nil {
		return HeldPaymentRecord{}, fmt.Errorf("release a held payment: %w", err)
	}
	if held.ID == uuid.Nil {
		return HeldPaymentRecord{}, fmt.Errorf("release a held payment: %w", ErrExternalAPINotFound)
	}
	return held, nil
}
