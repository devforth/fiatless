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

type rewindObservation struct{}

type rewindSource struct {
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

// Through the scanner's own rewind: a projection that raises there rolls back the whole rewind.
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
	// Without an ancestor row the scanner halts with a genesis mismatch instead of rewinding.
	seedRewindAncestor(t, orphan.db, inclusion.BlockchainID,
		inclusion.Position-1, inclusion.ParentHash)
	seedRewindCheckpoint(t, orphan.db, inclusion.BlockchainID, stream,
		inclusion.Position, inclusion.BlockID, inclusion.BlockHash)

	source := rewindSource{
		forkedHash: "0x" + strings.Repeat("f0", 32),
		position:   inclusion.Position,
		parentHash: inclusion.ParentHash,
		blockTime:  time.Now().UTC(),
	}
	scanner, err := scan.NewScanner[rewindObservation](
		orphan.db, scan.Envelopes[rewindObservation](source), rewindDecoder{}, writer, scan.Config{
			Stream: stream, BlockchainID: inclusion.BlockchainID,
			AllowlistRevision: latestAllowlistRevision(t, orphan.db, inclusion.BlockchainID),
			Owner:             "scanner-rewind", Provider: "rewind-test",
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
		) VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?, now(), now(), false, 0, now(), now())
	`, uuid.New(), blockchainID, stream, position+1, blockID, blockHash,
		latestAllowlistRevision(t, db, blockchainID), position, blockHash).Error; err != nil {
		t.Fatalf("seed the rewind checkpoint: %v", err)
	}
}
