package confirmationworker

import (
	"context"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// rewindObservation is the contents of a block on the fork the node now serves.
// It carries nothing: a reorg test is about the block that DISAPPEARED, and a
// replacement block with its own transactions would be testing ingestion.
type rewindObservation struct{}

type rewindSource struct {
	// forkedHash is what the node now reports at the orphaned block's height.
	// Different from the hash the checkpoint recorded, which is the whole
	// signal a reorg exists.
	forkedHash string
	position   uint64
	parentHash string
	blockTime  time.Time
}

func (s rewindSource) Heads(context.Context) (scan.Heads, error) {
	head := scan.Head{Position: s.position, Hash: s.forkedHash}
	return scan.Heads{
		Observed: head, Safe: &head, Finalized: &head, ObservedAt: s.blockTime,
	}, nil
}

func (s rewindSource) Header(_ context.Context, position uint64) (scan.BlockHeader, error) {
	return scan.BlockHeader{
		Position: position, Hash: s.hashAt(position),
		ParentHash: s.hashAt(position - 1), BlockTime: s.blockTime,
	}, nil
}

func (s rewindSource) Block(
	_ context.Context, position uint64,
) (scan.BlockEnvelope[rewindObservation], error) {
	return scan.BlockEnvelope[rewindObservation]{
		Position: position, Hash: s.hashAt(position),
		ParentHash: s.hashAt(position - 1), BlockTime: s.blockTime,
	}, nil
}

// hashAt keeps the fork's ancestry self-consistent: the orphaned height gets the
// forked hash, and every height below it keeps the hash the fixture ingested, so
// the rewind walks exactly one block back and stops.
func (s rewindSource) hashAt(position uint64) string {
	if position >= s.position {
		return s.forkedHash
	}
	return s.parentHash
}

type rewindDecoder struct{}

func (rewindDecoder) Decode(rewindObservation) (scan.DecodedTransaction, error) {
	return scan.DecodedTransaction{}, nil
}

// TestOutboundReorgProjectsInsideTheRealScannerRewind drives the orphan matrix
// through the canonical scanner's own rewind transaction rather than through a
// test-owned one.
//
// This is the difference that mattered when the projection was broken. The
// projector does not run on its own: the scanner calls it INSIDE the
// transaction that rewinds the block, so a projection that raises does not fail
// one withdrawal — it rolls back the entire rewind. The chain then cannot
// rewind past that block again, ever, and every deposit in the same block is
// lost with it. A test that opens its own transaction and calls the projector
// proves the projection's arithmetic; only the scanner proves the projection can
// live where it actually runs.
//
// Every lane and both attempts, because the shapes that broke the projection —
// a second attempt's extra reservations, an SPL payment's third settlement root
// — are exactly the ones whose failure would have arrived at COMMIT.
func TestOutboundReorgProjectsInsideTheRealScannerRewind(t *testing.T) {
	for _, lane := range reorgLanes {
		for _, attempt := range reorgAttempts {
			t.Run(lane.name+"/"+attempt.name, func(t *testing.T) {
				orphan := lane.seed(t, attempt.resign)
				rewindThroughTheCanonicalScanner(t, orphan)

				shape := lane.shape
				shape.signingGeneration = attempt.generation
				assertCanonicalOrphan(t, orphan.db, orphan.withdrawalID, shape)
			})
		}
	}
}

// rewindThroughTheCanonicalScanner composes a real scan.Scanner over the lane's
// own network, with the production canonical writer and the production
// confirmation processor as its reorg projector, and serves it a node that has
// forked at the block the withdrawal landed in.
func rewindThroughTheCanonicalScanner(t *testing.T, orphan laneOrphan) {
	t.Helper()

	var inclusion struct {
		BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
		BlockID      uuid.UUID `gorm:"column:inclusion_block_id"`
		Position     uint64    `gorm:"column:inclusion_position"`
		BlockHash    string    `gorm:"column:inclusion_block_hash"`
		ParentHash   string    `gorm:"column:parent_hash"`
	}
	if err := orphan.db.Raw(`
		SELECT transaction.blockchain_id, transaction.inclusion_block_id,
		       transaction.inclusion_position,
		       transaction.inclusion_block_hash, block.parent_hash
		  FROM chain_transactions transaction
		  JOIN chain_blocks block ON block.id = transaction.inclusion_block_id
		 WHERE transaction.id = ?
	`, orphan.transactionID).Scan(&inclusion).Error; err != nil {
		t.Fatalf("read the settled transaction's inclusion: %v", err)
	}
	if inclusion.BlockchainID == uuid.Nil || inclusion.BlockHash == "" {
		t.Fatalf("the settled transaction has no inclusion to orphan: %+v", inclusion)
	}

	processor, err := NewProcessor(orphan.db, "scanner-rewind")
	if err != nil {
		t.Fatalf("compose the confirmation processor: %v", err)
	}
	writer, err := canonical.NewWriter(orphan.db)
	if err != nil {
		t.Fatalf("compose the canonical writer: %v", err)
	}
	const stream = "live:rewind:test:v1"
	// The block the orphaned one descends from. A rewind walks the ancestry, so
	// without an ancestor to land on the scanner halts with a genesis mismatch
	// instead of rewinding — it cannot tell "the chain forked" from "this
	// deployment has never seen the chain this node is on".
	seedRewindAncestor(t, orphan.db, inclusion.BlockchainID,
		inclusion.Position-1, inclusion.ParentHash)
	seedRewindCheckpoint(t, orphan.db, inclusion.BlockchainID, stream,
		inclusion.Position, inclusion.BlockID, inclusion.BlockHash)

	source := rewindSource{
		// A hash the deployment has never seen at this height: the node is on
		// another branch, which is what a reorg IS.
		forkedHash: "0x" + strings.Repeat("f0", 32),
		position:   inclusion.Position,
		parentHash: inclusion.ParentHash,
		blockTime:  time.Now().UTC(),
	}
	scanner, err := scan.NewScanner[rewindObservation](
		orphan.db, source, rewindDecoder{}, writer, scan.Config{
			Stream: stream, BlockchainID: inclusion.BlockchainID,
			AllowlistRevision: 1, Owner: "scanner-rewind", Provider: "rewind-test",
			LeaseDuration: time.Minute, MaxReorgDepth: 8,
			ReorgProjector: processor,
		})
	if err != nil {
		t.Fatalf("compose the canonical scanner: %v", err)
	}

	result, err := scanner.RunOnce(t.Context())
	if err != nil {
		t.Fatalf("run the canonical scanner: %v", err)
	}
	if result.Outcome != scan.OutcomeRewound {
		t.Fatalf("scanner outcome = %q, want %q; the fork was not detected, so the "+
			"projection never ran inside a rewind at all",
			result.Outcome, scan.OutcomeRewound)
	}
}

// seedRewindAncestor records the block below the orphaned one, canonical and
// final, with the hash the orphaned block names as its parent.
func seedRewindAncestor(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID, position uint64, blockHash string,
) {
	t.Helper()
	if err := db.Exec(`
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'finalized', now(), now())
		ON CONFLICT DO NOTHING
	`, uuid.New(), blockchainID, position, blockHash,
		"0x"+strings.Repeat("a0", 32)).Error; err != nil {
		t.Fatalf("seed the ancestor block: %v", err)
	}
}

// seedRewindCheckpoint puts the lane's stream exactly one block past the
// transaction's inclusion, recording that block's hash — the state a healthy
// scanner is in the instant before the chain forks under it.
func seedRewindCheckpoint(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID,
	stream string, position uint64, blockID uuid.UUID, blockHash string,
) {
	t.Helper()
	if err := db.Exec(`
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash,
			allowlist_revision, version, observed_position, observed_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 1, 1, ?, ?, now(), now(), false, 0, now(), now())
	`, uuid.New(), blockchainID, stream, position+1, blockID, blockHash,
		position, blockHash).Error; err != nil {
		t.Fatalf("seed the rewind checkpoint: %v", err)
	}
}
