package ops

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Why the Skip door refused.
const (
	TransactionAlreadySkipped = "already_skipped"
	TransactionNotWaiting     = "not_waiting"
	TransactionIsOurs         = "transaction_is_ours"

	skipUnreadableConsoleAction = "admin_console.scanners.skip_unreadable"
	skipUnreadableAuditAction   = "chain_sync_checkpoint.skip_unreadable"
)

type SkipUnreadableRequest struct {
	NetworkID         uuid.UUID
	BlockHash, TxHash string
	// The person's word that they looked it up and the money did not leave any address of the install.
	NothingLeftOwnAddresses bool
	ConsoleDoor
}

type SkipUnreadableResult struct {
	NetworkID uuid.UUID `json:"network_id"`
	BlockHash string    `json:"block_hash"`
	TxHash    string    `json:"tx_hash"`
	DoorAnswer
}

// SkipUnreadable leaves out one transaction a scanner named as unreadable, in the block it named. Proof that it is ours
// refuses it: without its record a payout already paid is sent again. What no proof shows is the person's word.
func SkipUnreadable(ctx context.Context, db *gorm.DB, request SkipUnreadableRequest) (SkipUnreadableResult, error) {
	door, err := request.ConsoleDoor.checked()
	if err != nil {
		return SkipUnreadableResult{}, err
	}
	if db == nil || request.NetworkID == uuid.Nil || request.BlockHash == "" || request.TxHash == "" {
		return SkipUnreadableResult{}, fmt.Errorf("%w: a network, a block and a transaction are required",
			ErrInvalidConsoleDoor)
	}
	if !request.NothingLeftOwnAddresses {
		return SkipUnreadableResult{}, fmt.Errorf("%w: a person must attest that the money did not leave any address "+
			"of the install", ErrInvalidConsoleDoor)
	}
	key := []any{request.NetworkID, request.BlockHash, request.TxHash}
	var answer DoorAnswer
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var skipped bool
		found := tx.Raw(`
			SELECT skip_audit_event_id IS NOT NULL FROM unreadable_transactions
			 WHERE blockchain_id = ? AND block_hash = ? AND tx_hash = ? FOR UPDATE`, key...).Scan(&skipped)
		if found.Error != nil {
			return fmt.Errorf("load the unreadable transaction: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return fmt.Errorf("%w: network %s has no unreadable transaction %s in block %s", ErrConsoleDoorNotFound,
				request.NetworkID, request.TxHash, request.BlockHash)
		}
		// Never named block_hash or tx_hash: the console redacts a key that says hash.
		decision := map[string]any{"reason": door.Reason, "block": request.BlockHash, "transaction": request.TxHash,
			"nothing_left_own_addresses": true}
		person, err := ConsoleDoorActor(tx, skipUnreadableConsoleAction, request.NetworkID.String(), door, decision,
			skipUnreadableAuditAction)
		if err != nil {
			return err
		}
		if skipped {
			return &DoorRefusal{Code: TransactionAlreadySkipped, Message: "the transaction is already skipped"}
		}
		var waiting struct {
			Checkpoint uuid.UUID
			Position   int64
			Ours       bool
		}
		found = tx.Raw(`
			SELECT point.id AS checkpoint, waiting.block_position AS position, waiting.ours IS TRUE AS ours
			  FROM unreadable_transactions_waiting AS waiting
			  JOIN chain_sync_checkpoints AS point ON point.blockchain_id = waiting.blockchain_id
			   AND point.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
			 WHERE waiting.blockchain_id = ? AND waiting.block_hash = ? AND waiting.tx_hash = ?`, key...).Scan(&waiting)
		if found.Error != nil {
			return fmt.Errorf("ask what waits for the unreadable transaction: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return &DoorRefusal{Code: TransactionNotWaiting, Message: "nothing waits for this transaction any more"}
		}
		if waiting.Ours {
			return &DoorRefusal{Code: TransactionIsOurs, Message: "one of your own addresses made this transaction, " +
				"so it cannot be skipped"}
		}
		answer, err = recordDoorAudit(tx, door, person, auditEntry{
			Action: skipUnreadableAuditAction, TargetType: "chain_sync_checkpoint", TargetID: waiting.Checkpoint.String(),
			After: map[string]any{
				"block": request.BlockHash, "transaction": request.TxHash, "position": waiting.Position,
				"nothing_left_own_addresses": true,
			},
			Metadata: map[string]any{"blockchain_id": request.NetworkID.String()},
		})
		if err != nil {
			return err
		}
		written := tx.Exec(`
			UPDATE unreadable_transactions SET skip_audit_event_id = ?
			 WHERE blockchain_id = ? AND block_hash = ? AND tx_hash = ?`, append([]any{answer.AuditEventID}, key...)...)
		if written.Error != nil {
			return fmt.Errorf("skip the unreadable transaction: %w", written.Error)
		}
		if written.RowsAffected != 1 {
			return fmt.Errorf("the unreadable transaction changed while it was skipped: %d rows", written.RowsAffected)
		}
		return nil
	})
	if err != nil {
		return SkipUnreadableResult{}, err
	}
	return SkipUnreadableResult{NetworkID: request.NetworkID, BlockHash: request.BlockHash, TxHash: request.TxHash,
		DoorAnswer: answer}, nil
}
