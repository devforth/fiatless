package confirmationworker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"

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

func seedRewindAncestor(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID, position uint64, blockHash string,
) {
	t.Helper()
	if err := db.Exec(`
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', now(), now())
		ON CONFLICT DO NOTHING
	`, uuid.New(), blockchainID, position, blockHash,
		"0x"+strings.Repeat("a0", 32)).Error; err != nil {
		t.Fatalf("seed the ancestor block: %v", err)
	}
}
