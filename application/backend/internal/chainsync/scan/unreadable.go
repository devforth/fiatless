package scan

import (
	"context"
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Unreadable is a transaction the scanner cannot read, in one block, with who its signatures prove signed it.
type Unreadable struct {
	Position          uint64
	BlockHash, TxHash string
	Signers           []string
	// The account the node's answer says sent it, only a claim; "" when it does not show that and every signer.
	Sender string
}

// SkippedBy names an unreadable transaction for a person and answers whether one skipped it in this very block and no
// answer, this one included, proved it ours. Asked only once reading it failed, on the pool and never in a step's
// transaction, whose rollback would forget the name.
func SkippedBy(db *gorm.DB, blockchainID uuid.UUID) func(context.Context, Unreadable) (bool, error) {
	return func(ctx context.Context, unread Unreadable) (bool, error) {
		if err := db.WithContext(ctx).Exec(`
			INSERT INTO unreadable_transactions AS named
			       (blockchain_id, block_hash, tx_hash, block_position, signers, sender)
			VALUES (?, ?, ?, ?, ?::text[], NULLIF(?, ''))
			ON CONFLICT (blockchain_id, block_hash, tx_hash) DO UPDATE
			   SET asked_at = clock_timestamp(), sender = EXCLUDED.sender,
			       signers = ARRAY(SELECT DISTINCT unnest(named.signers || EXCLUDED.signers))`, blockchainID,
			unread.BlockHash, unread.TxHash, unread.Position, sqlfrag.TextArray(unread.Signers),
			unread.Sender).Error; err != nil {
			return false, fmt.Errorf("name the unreadable transaction %s: %w", unread.TxHash, err)
		}
		var skipped bool
		if err := db.WithContext(ctx).Raw(`
			SELECT skip_audit_event_id IS NOT NULL AND ours IS NOT TRUE FROM unreadable_transactions_judged
			 WHERE blockchain_id = ? AND block_hash = ? AND tx_hash = ?`, blockchainID, unread.BlockHash,
			unread.TxHash).Scan(&skipped).Error; err != nil {
			return false, fmt.Errorf("ask whether the unreadable transaction %s is skipped: %w", unread.TxHash, err)
		}
		return skipped, nil
	}
}
