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
	AssetStatesMoved int
}

// Callers hold the network lock and publish in the same transaction: gates compare against both
// the checkpoint's revision and the newest one, and a restart cannot repair the split.
func adoptWithinTransaction(
	tx *gorm.DB,
	blockchainID uuid.UUID,
	now time.Time,
) (AdoptionResult, error) {
	var target int64
	if err := tx.Raw(`
		SELECT COALESCE(max(revision), 0)
		  FROM asset_allowlist_revisions
		 WHERE blockchain_id = ? AND activated_at <= ?
	`, blockchainID, now).Scan(&target).Error; err != nil {
		return AdoptionResult{}, fmt.Errorf("read newest activated revision: %w", err)
	}
	if target <= 0 {
		return AdoptionResult{}, fmt.Errorf(
			"%w: network has no activated allowlist revision", ErrInvalidAdmission)
	}

	// Under deadlock_timeout for the rest of the attempt: a payout's send gate locks the checkpoint before the states,
	// so in a cycle this side times out and runs again first.
	if err := tx.Exec(`SET LOCAL lock_timeout = '500ms'`).Error; err != nil {
		return AdoptionResult{}, fmt.Errorf("bound the adoption's lock waits: %w", err)
	}
	// States before the checkpoint, in id order, as wallet activation takes them.
	if err := tx.Exec(`
		SELECT 1 FROM chain_asset_states WHERE blockchain_id = ? ORDER BY chain_asset_id FOR NO KEY UPDATE
	`, blockchainID).Error; err != nil {
		return AdoptionResult{}, fmt.Errorf("lock asset states for adoption: %w", err)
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

	// A state left at revision N stops being selectable for withdrawal or sweep once N+1 activates.
	states := tx.Exec(`
		UPDATE chain_asset_states
		   SET allowlist_revision = ?, updated_at = ?
		 WHERE blockchain_id = ? AND allowlist_revision <> ?
	`, target, now, blockchainID, target)
	if states.Error != nil {
		return AdoptionResult{}, fmt.Errorf("adopt revision on asset states: %w", states.Error)
	}

	return AdoptionResult{
		Revision: target, CheckpointsMoved: moved,
		AssetStatesMoved: int(states.RowsAffected),
	}, nil
}
