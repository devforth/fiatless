package ops

import (
	"context"
	"fmt"

	"fiatless/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A queued payout an incident's outflow pays exactly waits (sqlfrag.NoRepeatHold) until the fail door fails it, or an
// operator states that outflow paid something else: here per payout, or once for the outflow as they acknowledge it.

const (
	RepeatedPayoutNotHeld = "payout_not_held_by_an_outflow"

	releasePayoutConsoleAction = "admin_console.payouts.release_repeated"
	releasePayoutAuditAction   = "withdrawal.repeated_payout_released"
)

type ReleaseRepeatedPayoutRequest struct {
	WithdrawalID uuid.UUID
	ConsoleDoor
}

type ReleasedRepeatedPayout struct {
	WithdrawalID uuid.UUID `json:"payout_id"`
	NetworkID    uuid.UUID `json:"network_id"`
	// The outflows' transaction hashes it was released from.
	Transactions []string `json:"transactions"`
	DoorAnswer
}

func ReleaseRepeatedPayout(
	ctx context.Context, db *gorm.DB, request ReleaseRepeatedPayoutRequest,
) (ReleasedRepeatedPayout, error) {
	door, err := request.ConsoleDoor.checked()
	if err != nil {
		return ReleasedRepeatedPayout{}, err
	}
	if db == nil || request.WithdrawalID == uuid.Nil {
		return ReleasedRepeatedPayout{}, fmt.Errorf("%w: a payout is required", ErrInvalidConsoleDoor)
	}
	var released ReleasedRepeatedPayout
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var payout struct {
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
			Status       string    `gorm:"column:status"`
			Held         bool      `gorm:"column:held"`
		}
		// Locked first, as the fail door locks it: the two doors take turns, and a claim passes the row by. A gas
		// top-up leaves the treasury too; a sweep never repeats an outflow (outbound.NoRepeatHold).
		found := tx.Raw(`
			SELECT withdrawal.blockchain_id, withdrawal.chain_asset_id, withdrawal.status,
			       NOT `+sqlfrag.NoRepeatHold("withdrawal")+` AS held
			  FROM withdrawals AS withdrawal
			 WHERE withdrawal.id = ? AND withdrawal.kind <> 'sweep'
			   FOR UPDATE OF withdrawal`, request.WithdrawalID).Scan(&payout)
		if found.Error != nil {
			return fmt.Errorf("lock the payout: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return fmt.Errorf("%w: payout %s", ErrConsoleDoorNotFound, request.WithdrawalID)
		}
		person, err := consoleDoorActor(tx, releasePayoutConsoleAction, request.WithdrawalID.String(), door,
			map[string]any{"reason": door.Reason}, releasePayoutAuditAction)
		if err != nil {
			return err
		}
		if payout.Status != "queued" || !payout.Held {
			return &DoorRefusal{Code: RepeatedPayoutNotHeld, Message: fmt.Sprintf(
				"the payout is %s and no outflow holds it; this door releases only a queued payout that a treasury "+
					"incident's transaction pays exactly", payout.Status)}
		}
		var outflows []struct {
			TransactionID uuid.UUID `gorm:"column:chain_transaction_id"`
			TxHash        string    `gorm:"column:tx_hash"`
		}
		if err := tx.Raw(`
			SELECT DISTINCT incident.chain_transaction_id, landed.tx_hash
			  FROM (SELECT incident.blockchain_id, incident.chain_asset_id, incident.chain_transaction_id`+
			sqlfrag.RepeatIncidents+`) AS incident
			  JOIN chain_transactions AS landed ON landed.id = incident.chain_transaction_id
			 WHERE incident.blockchain_id = ? AND incident.chain_asset_id = ?
			   AND public.withdrawal_transfer_movement(?, incident.chain_transaction_id) = 'paid'
			   AND NOT EXISTS (SELECT 1 FROM repeated_payout_releases AS released
			                    WHERE released.withdrawal_id = ?
			                      AND released.chain_transaction_id = incident.chain_transaction_id)
			 ORDER BY landed.tx_hash`, payout.BlockchainID, payout.ChainAssetID, request.WithdrawalID,
			request.WithdrawalID).Scan(&outflows).Error; err != nil {
			return fmt.Errorf("find the outflows that pay the payout: %w", err)
		}
		if len(outflows) == 0 {
			return fmt.Errorf("the payout's hold names no outflow to release it from")
		}
		hashes := make([]string, 0, len(outflows))
		for _, outflow := range outflows {
			hashes = append(hashes, outflow.TxHash)
		}
		answer, err := recordDoorAudit(tx, door, person, auditEntry{
			Action: releasePayoutAuditAction, TargetType: "withdrawal", TargetID: request.WithdrawalID.String(),
			Before:   map[string]any{"status": payout.Status, "held_by": hashes},
			Metadata: map[string]any{"blockchain_id": payout.BlockchainID.String()},
		})
		if err != nil {
			return err
		}
		for _, outflow := range outflows {
			if err := tx.Exec(`
				INSERT INTO repeated_payout_releases (withdrawal_id, chain_transaction_id, audit_event_id)
				VALUES (?, ?, ?)`, request.WithdrawalID, outflow.TransactionID, answer.AuditEventID).Error; err != nil {
				return fmt.Errorf("release the payout from transaction %s: %w", outflow.TxHash, err)
			}
		}
		released = ReleasedRepeatedPayout{
			WithdrawalID: request.WithdrawalID, NetworkID: payout.BlockchainID, Transactions: hashes, DoorAnswer: answer,
		}
		return nil
	})
	if err != nil {
		return ReleasedRepeatedPayout{}, err
	}
	return released, nil
}
