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

// PageWriter commits a Bitcoin history page and, in the same transaction, tells
// the UTXO lane it owes outpoints below its high-water mark.
//
// # Why the two writes cannot be split
//
// The shared CanonicalPageWriter is enough on an account-model chain: canonical
// rows are the whole answer, and a balance follows from them. On Bitcoin they
// are only half. The spendable set lives in bitcoin_utxos, materialised by
// internal/bitcoinutxo walking a MONOTONIC cursor forward over confirmed
// canonical transactions — and imported history lands at the height it was
// mined, which for a pre-cutover address is far below wherever that cursor has
// already reached. Those rows would confirm normally and never be examined.
//
// Nothing about that failure is visible. The wallet reaches
// history_sync_status = 'completed', the deposit is credited from chain_effects,
// and bitcoin_utxos holds none of the wallet's coins — so every withdrawal and
// every consolidation reports insufficient funds against money the operator can
// see in the ledger. Pulling the trailing cursor back is what makes the import
// reachable, and doing it inside the page transaction is what makes the
// obligation exactly as durable as the rows that created it: there is no window
// in which imported history exists with no record that its outpoints are owed.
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
	// The canonical write FIRST, so its validation — network, allowlist
	// revision, provider, and every transaction being at or below the frozen
	// boundary — has refused a bad page before anything else is written for it.
	// Only the batch is handed over: the shared writer refuses a history
	// transaction that carries a block ID, and it is right to.
	inner := historybackfill.Page{
		OpaqueCursor: page.OpaqueCursor, Payload: imported.Batch, Done: page.Done,
	}
	if err := w.canonical.WriteHistoryPage(ctx, tx, job, inner); err != nil {
		return err
	}
	if len(imported.Batch.Transactions) == 0 {
		// A page that imported nothing owes nothing. This is the ordinary case
		// for the first pages of a wallet with post-cutover traffic, whose
		// discovery rows are all above the boundary.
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
	// The OLDEST position on the page, not the newest and not each of them.
	// Pulling back to the oldest re-covers every height above it, which is what
	// makes the lane immune to the order Esplora served these in: a coin
	// discovered after the transaction that spent it still gets created before
	// that spend is re-applied.
	return bitcoinutxo.ReplayFrom(tx, job.BlockchainID, oldest)
}

// recordBlocks gives every imported transaction the block provenance a coin has
// to name.
//
// bitcoin_utxos.observed_block_id is NOT NULL and references chain_blocks, so
// without this the imported rows are canonical, confirmable, credited — and
// unmaterialisable. The identity written here is the node's, carried out of the
// same envelope the effects were decoded from, never the address index's.
//
// The insert is deliberately narrow. An existing row for the same
// (position, hash) is left completely alone: its status and finality belong to
// the live scanner, and history has no standing to promote or demote a block the
// scanner has an opinion about. A canonical row at the same position with a
// DIFFERENT hash is not reconciled either — the unique index refuses the insert
// and the page fails, which is the correct outcome for two blocks claiming one
// height.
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
		// finality is `provisional`, matching the batch. History promotes
		// nothing: the confirmation worker owns every advance past provisional
		// for imported and live rows alike.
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
	// The link is pinned to the exact position AND hash the transaction was
	// written with, and only fills a NULL. A transaction the live scanner
	// already anchored keeps the scanner's block. The position list bounds the
	// statement to this page rather than to every unanchored transaction on the
	// network, which on a long-running deployment is an unbounded scan.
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

// HandleHistoryPageRollback delegates to the canonical writer, which persists a
// content conflict as durable evidence after the page transaction has rolled
// back. Nothing is owed to the UTXO lane in that path: the canonical rows this
// writer would have replayed for did not commit.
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
