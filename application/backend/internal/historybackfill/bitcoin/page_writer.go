package bitcoin

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
)

// PageWriter pulls the UTXO lane's cursor back below the imported heights in the same transaction;
// otherwise the rows credit the ledger but never enter bitcoin_utxos, and withdrawals find no funds.
type PageWriter struct {
	canonical *historybackfill.CanonicalPageWriter
}

func NewPageWriter(writer *canonical.Writer) (*PageWriter, error) {
	inner, err := historybackfill.NewCanonicalPageWriter(writer)
	if err != nil {
		return nil, err
	}
	return &PageWriter{canonical: inner}, nil
}

func (w *PageWriter) WriteHistoryPage(
	ctx context.Context,
	tx *gorm.DB,
	job historybackfill.Job,
	page historybackfill.Page,
) error {
	if w == nil || w.canonical == nil {
		return errors.New("Bitcoin history page writer is not initialized")
	}
	imported, ok := page.Payload.(ImportedPage)
	if !ok {
		return fmt.Errorf("%w: Bitcoin history payload has type %T, want ImportedPage",
			historybackfill.ErrInvalidPage, page.Payload)
	}
	// Canonical write first, so its validation refuses a bad page before anything else is written.
	inner := historybackfill.Page{
		OpaqueCursor: page.OpaqueCursor, Payload: imported.Batch, Done: page.Done,
	}
	if err := w.canonical.WriteHistoryPage(ctx, tx, job, inner); err != nil {
		return err
	}
	if len(imported.Batch.Transactions) == 0 {
		return nil
	}
	if err := w.recordBlocks(tx, job, imported); err != nil {
		return err
	}
	oldest := imported.Batch.Transactions[0].Block.Position
	for _, transaction := range imported.Batch.Transactions[1:] {
		if transaction.Block.Position < oldest {
			oldest = transaction.Block.Position
		}
	}
	// Replay from the oldest position, so a coin found after its spend is created before the spend re-applies.
	return bitcoinutxo.ReplayFrom(tx, job.BlockchainID, oldest)
}

// An existing (position, hash) row is the live scanner's and left alone; a different hash at the
// same position fails the page on the unique index, as it should.
func (w *PageWriter) recordBlocks(
	tx *gorm.DB, job historybackfill.Job, imported ImportedPage,
) error {
	positions := make([]int64, 0, len(imported.Blocks))
	for _, block := range imported.Blocks {
		positions = append(positions, block.Position)
		if block.Position < 0 || strings.TrimSpace(block.Hash) == "" ||
			strings.TrimSpace(block.ParentHash) == "" || block.BlockTime.IsZero() {
			return fmt.Errorf("%w: imported Bitcoin block %d has an incomplete identity",
				historybackfill.ErrInvalidPage, block.Position)
		}
		if err := tx.Exec(`
			INSERT INTO chain_blocks (
				id, blockchain_id, position, block_hash, parent_hash, block_time,
				status, metadata, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, 'canonical',
				jsonb_build_object('stream', ?::text), clock_timestamp(), clock_timestamp())
			ON CONFLICT (blockchain_id, position, block_hash)
			WHERE block_hash IS NOT NULL DO NOTHING
		`, uuid.New(), job.BlockchainID, block.Position, block.Hash,
			block.ParentHash, block.BlockTime.UTC(), job.Stream).Error; err != nil {
			return fmt.Errorf("record imported Bitcoin block %d: %w", block.Position, err)
		}
	}
	if len(positions) == 0 {
		return nil
	}
	// Only fills a NULL: a transaction the live scanner anchored keeps the scanner's block.
	if err := tx.Exec(`
		UPDATE chain_transactions AS ct
		   SET inclusion_block_id = block.id, updated_at = clock_timestamp()
		  FROM chain_blocks AS block
		 WHERE ct.blockchain_id = ?
		   AND ct.inclusion_position IN ?
		   AND ct.inclusion_block_id IS NULL
		   AND block.blockchain_id = ct.blockchain_id
		   AND block.position = ct.inclusion_position
		   AND block.block_hash = ct.inclusion_block_hash
	`, job.BlockchainID, positions).Error; err != nil {
		return fmt.Errorf("link imported Bitcoin transactions to their blocks: %w", err)
	}
	return nil
}

func (w *PageWriter) HandleHistoryPageRollback(
	ctx context.Context,
	job historybackfill.Job,
	page historybackfill.Page,
	cause error,
) error {
	if w == nil || w.canonical == nil {
		return errors.New("Bitcoin history page writer is not initialized")
	}
	return w.canonical.HandleHistoryPageRollback(ctx, job, page, cause)
}

var _ historybackfill.PageWriter = (*PageWriter)(nil)
var _ historybackfill.PageRollbackHandler = (*PageWriter)(nil)
