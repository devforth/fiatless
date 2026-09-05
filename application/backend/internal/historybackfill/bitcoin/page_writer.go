package bitcoin

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/bitcoinutxo"
	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/historybackfill"
)

// PageWriter commits a Bitcoin history page and, in the same transaction,
// pulls the UTXO lane's monotonic cursor back below the imported heights.
// Imported history lands far below wherever that cursor has reached, so
// without the pull-back the rows would confirm, credit the ledger, and never
// enter bitcoin_utxos: every withdrawal would report insufficient funds
// against money visible in the ledger.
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
	// The canonical write first, so its validation refuses a bad page before
	// anything else is written. Only the batch: the shared writer refuses a
	// history transaction that carries a block ID.
	inner := historybackfill.Page{
		OpaqueCursor: page.OpaqueCursor, Payload: imported.Batch, Done: page.Done,
	}
	if err := w.canonical.WriteHistoryPage(ctx, tx, job, inner); err != nil {
		return err
	}
	if len(imported.Batch.Transactions) == 0 {
		// A page that imported nothing owes nothing.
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
	// The OLDEST position on the page: re-covering every height above it means
	// a coin discovered after the transaction that spent it is still created
	// before that spend is re-applied.
	return bitcoinutxo.ReplayFrom(tx, job.BlockchainID, oldest)
}

// recordBlocks gives every imported transaction the block provenance a coin
// must name: bitcoin_utxos.observed_block_id is NOT NULL and references
// chain_blocks. An existing (position, hash) row is left alone, its status
// being the live scanner's; a different hash at the same position fails the
// page on the unique index, correctly.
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
		// Provisional, matching the batch: the confirmation worker owns every
		// advance past it.
		if err := tx.Exec(`
			INSERT INTO chain_blocks (
				id, blockchain_id, position, block_hash, parent_hash, block_time,
				status, finality, metadata, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, 'canonical', 'provisional',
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
	// Pinned to the exact position and hash, and only fills a NULL: a
	// transaction the live scanner anchored keeps the scanner's block. The
	// position list bounds the statement to this page.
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

// HandleHistoryPageRollback delegates to the canonical writer; the rolled-back
// rows owe the UTXO lane nothing.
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
