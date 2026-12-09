package historybackfill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type CanonicalPageWriter struct {
	writer *canonical.Writer
}

func NewCanonicalPageWriter(writer *canonical.Writer) (*CanonicalPageWriter, error) {
	if writer == nil {
		return nil, errors.New("canonical history page writer requires a canonical SQL writer")
	}
	return &CanonicalPageWriter{writer: writer}, nil
}

func (w *CanonicalPageWriter) WriteHistoryPage(
	ctx context.Context,
	tx *gorm.DB,
	job Job,
	page Page,
) error {
	if w == nil || w.writer == nil || tx == nil {
		return errors.New("canonical history page writer is not initialized")
	}
	batch, ok := page.Payload.(canonical.Batch)
	if !ok {
		return fmt.Errorf("%w: canonical history payload has type %T, want canonical.Batch", ErrInvalidPage, page.Payload)
	}
	if err := validateCanonicalBatchIdentity(job, batch); err != nil {
		return err
	}
	if err := fenceOnTheLiveChain(tx.WithContext(ctx), job, batch, page.Read); err != nil {
		return err
	}
	_, err := w.writer.WriteTx(ctx, tx, batch)
	return err
}

type pageBlock struct {
	position int64
	hash     string
}

// The rewind reaches rows only through the blocks it stores, so a page writes only at a block the live scanner holds
// canonical, or at a position below its anchor (none stored, at or below the checkpoint) that no rewind can reach.
func fenceOnTheLiveChain(tx *gorm.DB, job Job, batch canonical.Batch, read []canonical.BlockReference) error {
	seen := make(map[pageBlock]struct{}, len(read)+len(batch.Transactions))
	blocks := make([]pageBlock, 0, len(read)+len(batch.Transactions))
	add := func(position int64, hash string) error {
		block := pageBlock{position: position, hash: strings.TrimSpace(hash)}
		if block.position < 0 || block.hash == "" {
			return fmt.Errorf("%w: history read block %d has no position or hash", ErrInvalidPage, position)
		}
		if _, repeat := seen[block]; !repeat {
			seen[block] = struct{}{}
			blocks = append(blocks, block)
		}
		return nil
	}
	for _, transaction := range batch.Transactions {
		if err := add(transaction.Block.Position, transaction.Block.Hash); err != nil {
			return err
		}
	}
	for _, block := range read {
		if err := add(block.Position, block.Hash); err != nil {
			return err
		}
	}
	if len(blocks) == 0 {
		return nil
	}
	var boundary struct {
		CheckpointStream string `json:"checkpoint_stream"`
	}
	if err := json.Unmarshal(job.FrozenUpperBoundary, &boundary); err != nil || boundary.CheckpointStream == "" {
		return fmt.Errorf("%w: canonical history boundary names no live checkpoint stream", ErrInvalidBoundary)
	}
	// KEY SHARE: the scanner's reorg fence and rewind lock FOR UPDATE, so neither orphans a block until this commits.
	var checkpoint struct {
		NextPosition int64 `gorm:"column:next_position"`
	}
	locked := tx.Raw(`
		SELECT next_position FROM chain_sync_checkpoints
		 WHERE blockchain_id = ? AND stream = ?
		   FOR KEY SHARE
	`, job.BlockchainID, boundary.CheckpointStream).Scan(&checkpoint)
	if locked.Error != nil {
		return fmt.Errorf("lock the live checkpoint for a history page: %w", locked.Error)
	}
	if locked.RowsAffected != 1 {
		return historyBlockNotCanonical(fmt.Sprintf(
			"this network has no live scanner checkpoint %s, so no block the page read can be checked; the page "+
				"is read again by itself once the scanner is provisioned", boundary.CheckpointStream))
	}
	positions := make([]int64, 0, len(blocks))
	for _, block := range blocks {
		positions = append(positions, block.position)
	}
	var stored []struct {
		Position  int64  `gorm:"column:position"`
		BlockHash string `gorm:"column:block_hash"`
	}
	// KEY SHARE: retention skips a locked block, so one the page links (Bitcoin's) is not pruned before it does.
	if err := tx.Raw(`
		SELECT position, block_hash FROM chain_blocks
		 WHERE blockchain_id = ? AND position IN ? AND status = 'canonical'
		   FOR KEY SHARE
	`, job.BlockchainID, positions).Scan(&stored).Error; err != nil {
		return fmt.Errorf("read the live scanner's blocks for a history page: %w", err)
	}
	held := make(map[int64]string, len(stored))
	for _, row := range stored {
		held[row.Position] = row.BlockHash
	}
	sort.Slice(blocks, func(left, right int) bool {
		if blocks[left].position != blocks[right].position {
			return blocks[left].position < blocks[right].position
		}
		return blocks[left].hash < blocks[right].hash
	})
	for _, block := range blocks {
		hash, scanned := held[block.position]
		if scanned && hash == block.hash {
			continue
		}
		if !scanned && block.position < checkpoint.NextPosition {
			continue
		}
		if scanned {
			return historyBlockNotCanonical(fmt.Sprintf(
				"history read block %d as %s, but the live scanner (%s) holds %s at that height; the page is read "+
					"again by itself once they agree. If it lasts, the scanner is halted (its checkpoint's halt_reason) "+
					"or the network's node (TRON_NODE_ADDRESS or <NETWORK>_NODE_URL) answers from more than one fork",
				block.position, block.hash, boundary.CheckpointStream, hash))
		}
		return historyBlockNotCanonical(fmt.Sprintf(
			"history read block %d as %s, which the live scanner (%s, through block %d) has not reached since its "+
				"last rewind; the page is read again by itself once it has. If it lasts, the scanner is halted "+
				"(its checkpoint's halt_reason)",
			block.position, block.hash, boundary.CheckpointStream, checkpoint.NextPosition-1))
	}
	return nil
}

// Clears by itself once the scanner settles, so it waits without spending an attempt.
func historyBlockNotCanonical(diagnostic string) *SafeError {
	return &SafeError{
		Code:          "history_block_not_canonical",
		PublicMessage: "Wallet history synchronization is waiting for the live scanner to settle and will be retried.",
		Retryable:     true,
		BackPressure:  true,
		Diagnostic:    diagnostic,
	}
}

// Called after the page transaction rolled back, so the conflict evidence outlives it.
func (w *CanonicalPageWriter) HandleHistoryPageRollback(
	ctx context.Context,
	job Job,
	_ Page,
	cause error,
) error {
	if w == nil || w.writer == nil {
		return errors.New("canonical history page writer is not initialized")
	}
	var conflict *canonical.ContentConflictError
	if !errors.As(cause, &conflict) {
		return nil
	}
	if conflict.BlockchainID != job.BlockchainID {
		return fmt.Errorf("%w: conflict network %s differs from history job network %s",
			ErrInvalidPage, conflict.BlockchainID, job.BlockchainID)
	}
	if err := w.writer.PersistConflict(ctx, conflict); err != nil {
		return err
	}
	conflict.Persisted = true
	return nil
}

type canonicalBoundary struct {
	Position *int64 `json:"position"`
}

func validateCanonicalBatchIdentity(job Job, batch canonical.Batch) error {
	if job.ID == uuid.Nil || job.BlockchainID == uuid.Nil || job.AllowlistRevision <= 0 {
		return fmt.Errorf("%w: canonical history job identity is incomplete", ErrInvalidPage)
	}
	if batch.BlockchainID != job.BlockchainID {
		return fmt.Errorf("%w: canonical batch network differs from claimed history job", ErrInvalidPage)
	}
	if batch.AllowlistRevision != job.AllowlistRevision {
		return fmt.Errorf("%w: canonical batch allowlist revision differs from claimed history job", ErrInvalidPage)
	}
	if batch.Source != models.ChainEventSourceIndexer || batch.Status != models.ChainEventStatusObserved {
		return fmt.Errorf("%w: history canonical batch must be an observed indexer batch", ErrInvalidPage)
	}
	if strings.TrimSpace(batch.Provider) != job.Provider || batch.Provider != job.Provider {
		return fmt.Errorf("%w: canonical batch provider differs from claimed history job", ErrInvalidPage)
	}
	var boundary canonicalBoundary
	if err := json.Unmarshal(job.FrozenUpperBoundary, &boundary); err != nil ||
		boundary.Position == nil || *boundary.Position < 0 {
		return fmt.Errorf("%w: canonical history boundary has no valid position", ErrInvalidBoundary)
	}
	for _, transaction := range batch.Transactions {
		if transaction.Block.ID != nil {
			return fmt.Errorf("%w: public-indexer history cannot supply an authoritative block ID", ErrInvalidPage)
		}
		if transaction.Block.Position < 0 || transaction.Block.Position > *boundary.Position {
			return fmt.Errorf("%w: history transaction position %d exceeds frozen boundary %d",
				ErrInvalidPage, transaction.Block.Position, *boundary.Position)
		}
	}
	return nil
}

var _ PageWriter = (*CanonicalPageWriter)(nil)
var _ PageRollbackHandler = (*CanonicalPageWriter)(nil)
