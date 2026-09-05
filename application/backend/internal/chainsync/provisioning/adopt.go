package provisioning

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	// ErrScannerBusy means a live scanner lease is held on a checkpoint that
	// must move. Adoption refuses rather than changing the revision under a
	// scanner that is mid-cycle. The caller retries: the lease is only held
	// during a cycle, so a window opens between blocks.
	ErrScannerBusy = errors.New("canonical scanner holds a live checkpoint lease")
	// ErrCheckpointHalted means a checkpoint is halted for operator attention.
	// Adoption will not quietly re-point a checkpoint someone is investigating.
	ErrCheckpointHalted = errors.New("canonical checkpoint is halted")
)

// AdoptionResult records what a revision adoption moved.
type AdoptionResult struct {
	Revision         int64
	CheckpointsMoved int
	AssetStatesMoved int
}

// adoptWithinTransaction re-points a network's live canonical state at the
// newest activated allowlist revision, in the same transaction that publishes
// it. Callers must already hold the network lock.
//
// Publishing without adopting is a chain-wide outage: one family of gates
// requires an object's revision to equal the CHECKPOINT's, the other requires
// it to equal the NEWEST ACTIVATED revision, and both hold only while the two
// agree — so revision N+1 stops every withdrawal, broadcast and sweep on the
// chain being selected. A restart does not repair the split: the runtime pins
// itself to the newest revision and refuses to start against a checkpoint that
// still says N. Adoption is fenced, not forced: a checkpoint under a live lease
// is left alone, or its scanner would commit a block tagged N under a row that
// now reads N+1.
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

	// Lock every checkpoint for this network first, and refuse the whole
	// adoption if any of them is unsafe to move. Moving some and not others
	// would leave the chain in exactly the split state this function exists to
	// prevent.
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

	// Existing assets must move too. The gates compare an asset state's own
	// revision against the newest activated one, so an asset left behind at N
	// stops being selectable for withdrawal or sweep the moment N+1 activates —
	// a token that was working yesterday silently stops today.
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
