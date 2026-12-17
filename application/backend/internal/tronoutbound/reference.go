package tronoutbound

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Back-pressure, not a fault: it clears once the scanner holds a healthy block within the lag its gate admits.
var ErrReferenceUnscanned = errors.New("the Tron scanner holds no healthy block, within the lag the payout gate " +
	"admits of the node's head, to sign under")

// raw_data names its network only by the reference block, so it is the scanner's newest block, never the node's head:
// a node naming another network's head would get bytes signed that are valid there. head is the node's height, read
// only to refuse a scan that stopped further behind it than the gate admits.
func ScannedReference(ctx context.Context, db *gorm.DB, networkID uuid.UUID, head int64) (ReferenceBlock, error) {
	if db == nil || ctx == nil {
		return ReferenceBlock{}, ErrInvalidStore
	}
	var newest struct {
		Position int64  `gorm:"column:position"`
		Hash     string `gorm:"column:block_hash"`
	}
	result := db.WithContext(ctx).Raw(`
		SELECT block.position, block.block_hash
		  FROM chain_sync_checkpoints AS checkpoint
		  JOIN chain_blocks AS block
		    ON block.id = checkpoint.last_block_id
		   AND block.blockchain_id = checkpoint.blockchain_id
		   AND block.status = 'canonical'
		 WHERE checkpoint.blockchain_id = ?
		   AND checkpoint.stream = ?
		   AND `+sqlfrag.HealthyCheckpoint+`
		   AND public.scanner_lag_within_confirmations(checkpoint.blockchain_id, ?::bigint - block.position)
	`, networkID, chaintron.Stream, head).Scan(&newest)
	if result.Error != nil {
		return ReferenceBlock{}, fmt.Errorf("read the Tron scanner's newest block: %w", result.Error)
	}
	stored, err := chainhash.Block(chainhash.Tron, newest.Hash)
	if result.RowsAffected != 1 || err != nil || stored != newest.Hash {
		return ReferenceBlock{}, ErrReferenceUnscanned
	}
	id, err := hex.DecodeString(stored)
	if err != nil {
		return ReferenceBlock{}, ErrReferenceUnscanned
	}
	return ReferenceBlock{Number: newest.Position, ID: id}, nil
}
