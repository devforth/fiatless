package provisioning

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	// Retry between blocks.
	ErrScannerBusy      = errors.New("canonical scanner holds a live checkpoint lease")
	ErrCheckpointHalted = errors.New("canonical checkpoint is halted")
)

type AdoptionResult struct {
	Revision         int64
	CheckpointsMoved int
}

// NewestAllowlistRevision is zero for a network that has none; under LockAdmissionNetwork none is published after it.
func NewestAllowlistRevision(tx *gorm.DB, blockchainID uuid.UUID) (newest int64, err error) {
	err = tx.Raw(`SELECT COALESCE(max(revision), 0) FROM asset_allowlist_revisions WHERE blockchain_id = ?`,
		blockchainID).Scan(&newest).Error
	return newest, err
}

// Callers hold the network lock and publish in the same transaction: the scanner decodes at its checkpoint's
// revision, so a published revision no checkpoint adopted would go unread until a restart.
func adoptWithinTransaction(
	tx *gorm.DB,
	blockchainID uuid.UUID,
	now time.Time,
) (AdoptionResult, error) {
	target, err := NewestAllowlistRevision(tx, blockchainID)
	if err != nil {
		return AdoptionResult{}, fmt.Errorf("read newest revision: %w", err)
	}
	if target <= 0 {
		return AdoptionResult{}, fmt.Errorf(
			"%w: network has no allowlist revision", ErrInvalidAdmission)
	}

	// A payout's send gate holds the checkpoint key-shared while it broadcasts: this side times out and runs again.
	if err := tx.Exec(`SET LOCAL lock_timeout = '500ms'`).Error; err != nil {
		return AdoptionResult{}, fmt.Errorf("bound the adoption's lock waits: %w", err)
	}
	// All or nothing: moving some checkpoints and not others is the split this prevents.
	type checkpointRow struct {
		ID                uuid.UUID  `gorm:"column:id"`
		AllowlistRevision int64      `gorm:"column:allowlist_revision"`
		LeaseExpiresAt    *time.Time `gorm:"column:lease_expires_at"`
		HaltedAt          *time.Time `gorm:"column:halted_at"`
	}
	var checkpoints []checkpointRow
	if err := tx.Raw(`
		SELECT id, allowlist_revision, lease_expires_at, halted_at
		  FROM chain_sync_checkpoints
		 WHERE blockchain_id = ?
		 ORDER BY stream
		 FOR UPDATE
	`, blockchainID).Scan(&checkpoints).Error; err != nil {
		return AdoptionResult{}, fmt.Errorf("lock checkpoints for adoption: %w", err)
	}
	for _, checkpoint := range checkpoints {
		if checkpoint.AllowlistRevision == target {
			continue
		}
		if checkpoint.HaltedAt != nil {
			return AdoptionResult{}, fmt.Errorf(
				"%w: checkpoint %s", ErrCheckpointHalted, checkpoint.ID)
		}
		if checkpoint.LeaseExpiresAt != nil && checkpoint.LeaseExpiresAt.After(now) {
			return AdoptionResult{}, fmt.Errorf(
				"%w: checkpoint %s until %s",
				ErrScannerBusy, checkpoint.ID, checkpoint.LeaseExpiresAt.UTC())
		}
	}

	moved := 0
	for _, checkpoint := range checkpoints {
		if checkpoint.AllowlistRevision == target {
			continue
		}
		result := tx.Exec(`
			UPDATE chain_sync_checkpoints
			   SET allowlist_revision = ?, updated_at = ?
			 WHERE id = ? AND allowlist_revision = ?
		`, target, now, checkpoint.ID, checkpoint.AllowlistRevision)
		if result.Error != nil {
			return AdoptionResult{}, fmt.Errorf(
				"adopt revision on checkpoint %s: %w", checkpoint.ID, result.Error)
		}
		if result.RowsAffected != 1 {
			return AdoptionResult{}, fmt.Errorf(
				"%w: checkpoint %s changed concurrently", ErrAllowlistRaced, checkpoint.ID)
		}
		moved++
	}
	return AdoptionResult{Revision: target, CheckpointsMoved: moved}, nil
}
