package ops

import (
	"context"
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A queued payout an incident's outflow pays exactly waits (sqlfrag.NoRepeatHold) until the fail door fails it, or an
// operator states that outflow paid something else: here per payout, or once for the outflow as they acknowledge it. One
// equal to an earlier payout that may still land waits until that one cannot: nobody releases it, since both would pay.

const (
	RepeatedPayoutNotHeld        = "payout_not_held_by_an_outflow"
	RepeatedPayoutEarlierMayLand = "earlier_payout_may_land"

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
			Attempts     int       `gorm:"column:attempt_count"`
			MaxAttempts  int       `gorm:"column:max_attempts"`
		}
		// Locked first, as the fail door locks it: the two doors take turns, and a claim passes the row by.
		found := tx.Raw(`
			SELECT withdrawal.blockchain_id, withdrawal.chain_asset_id, withdrawal.status,
			       withdrawal.attempt_count, withdrawal.max_attempts,
			       NOT `+sqlfrag.NoRepeatHold("withdrawal")+` AS held
			  FROM withdrawals AS withdrawal
			 WHERE withdrawal.id = ? AND withdrawal.kind = 'payout'
			   FOR UPDATE OF withdrawal`, request.WithdrawalID).Scan(&payout)
		if found.Error != nil {
			return fmt.Errorf("lock the payout: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return fmt.Errorf("%w: payout %s", ErrConsoleDoorNotFound, request.WithdrawalID)
		}
		person, err := ConsoleDoorActor(tx, releasePayoutConsoleAction, request.WithdrawalID.String(), door,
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
		// The payout page names these same transfers, so its Send anyway button and this door agree.
		if err := tx.Raw(`
			SELECT DISTINCT held.chain_transaction_id, held.tx_hash
			  FROM public.payout_held_by(?) AS held
			 ORDER BY held.tx_hash`, request.WithdrawalID).Scan(&outflows).Error; err != nil {
			return fmt.Errorf("find the outflows that pay the payout: %w", err)
		}
		if len(outflows) == 0 {
			return fmt.Errorf("the payout's hold names no outflow to release it from")
		}
		hashes := make([]string, 0, len(outflows))
		for _, outflow := range outflows {
			if outflow.TransactionID == uuid.Nil {
				return &DoorRefusal{Code: RepeatedPayoutEarlierMayLand, Message: "an earlier payout of the same amount to " +
					"the same address may still land with transaction " + outflow.TxHash + ", and then both would pay; " +
					"once that transaction cannot land, this payout goes out by itself, can be released, or fails if its " +
					"attempts are spent"}
			}
			hashes = append(hashes, outflow.TxHash)
		}
		entry := auditEntry{
			Action: releasePayoutAuditAction, TargetType: "withdrawal", TargetID: request.WithdrawalID.String(),
			Before:   map[string]any{"held_by": hashes},
			After:    map[string]any{"held_by": []string{}},
			Metadata: map[string]any{"blockchain_id": payout.BlockchainID.String()},
		}
		if payout.Attempts >= payout.MaxAttempts { // as the update below raises them
			entry.Before["max_attempts"] = payout.MaxAttempts
			entry.After["max_attempts"] = payout.MaxAttempts + payout.Attempts
		}
		answer, err := recordDoorAudit(tx, door, person, entry)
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
		// With its attempts spent it would end as failed, not go out: it gets as many again.
		if err := tx.Exec(`
			UPDATE withdrawals SET max_attempts = max_attempts + attempt_count, updated_at = clock_timestamp()
			 WHERE id = ? AND attempt_count >= max_attempts`, request.WithdrawalID).Error; err != nil {
			return fmt.Errorf("give the payout its attempts again: %w", err)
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
