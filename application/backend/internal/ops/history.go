package ops

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	historyevm "github.com/devforth/fiatless/application/backend/internal/historybackfill/evm"
)

// Why the console's Retry on a wallet's history refused.
const (
	HistoryNotFailed         = "history_not_failed"
	HistoryAddressUsedBefore = "address_used_before"

	resumeHistoryConsoleAction = "admin_console.history.resume"
	resumeHistoryAuditAction   = "history.resume"
)

type ResumeHistoryRequest struct {
	// A customer's deposit wallet, or a treasury by its wallet_meta row.
	WalletID uuid.UUID
	ConsoleDoor
}

type ResumedHistory struct {
	WalletID  uuid.UUID `json:"wallet_id"`
	NetworkID uuid.UUID `json:"network_id"`
	DoorAnswer
}

// Clears only the wallet's failure; the chain module's enrollment pass re-enqueues it, so no chain's
// history contract is copied here. Re-importing the overlap is free: canonical rows key on chain identity.
func ResumeWalletHistory(ctx context.Context, db *gorm.DB, request ResumeHistoryRequest) (ResumedHistory, error) {
	door, err := request.ConsoleDoor.checked()
	if err != nil {
		return ResumedHistory{}, err
	}
	if db == nil || request.WalletID == uuid.Nil {
		return ResumedHistory{}, fmt.Errorf("%w: a wallet is required", ErrInvalidConsoleDoor)
	}
	var resumed ResumedHistory
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current struct {
			BlockchainID              uuid.UUID
			HistorySyncStatus         string
			HistorySyncFailureCode    string
			HistorySyncFailureMessage string
		}
		const columns = `blockchain_id, history_sync_status, COALESCE(history_sync_failure_code, '') AS
			history_sync_failure_code, COALESCE(history_sync_failure_message, '') AS history_sync_failure_message`
		table, targetType, stamp := "deposit_wallets", "deposit_wallet", ", updated_at = clock_timestamp()"
		found := tx.Raw(`SELECT `+columns+` FROM deposit_wallets WHERE id = ? FOR UPDATE`, request.WalletID).Scan(&current)
		if found.Error == nil && found.RowsAffected == 0 {
			// The treasury's row has no updated_at.
			table, targetType, stamp = "wallet_meta", "main_wallet", ""
			found = tx.Raw(`SELECT `+columns+` FROM wallet_meta WHERE id = ? FOR UPDATE`, request.WalletID).Scan(&current)
		}
		if found.Error != nil {
			return fmt.Errorf("lock the wallet whose history is resumed: %w", found.Error)
		}
		if found.RowsAffected == 0 {
			return fmt.Errorf("%w: no customer address or treasury %s", ErrConsoleDoorNotFound, request.WalletID)
		}
		person, err := ConsoleDoorActor(tx, resumeHistoryConsoleAction, request.WalletID.String(), door,
			map[string]any{"reason": door.Reason}, resumeHistoryAuditAction)
		if err != nil {
			return err
		}
		if current.HistorySyncStatus != "failed" {
			return &DoorRefusal{Code: HistoryNotFailed, Message: "the wallet's history has not failed: it is " +
				current.HistorySyncStatus}
		}
		// Owner rule: an address that failed the freshness check is never treated as fresh; the Count covers it.
		switch current.HistorySyncFailureCode {
		case historyevm.NodeStateNonceNonzeroCode, historyevm.NodeStateCodePresentCode, historybackfill.UsedBeforeCode:
			return &DoorRefusal{Code: HistoryAddressUsedBefore, Message: "the address was used before Fiatless, so no " +
				"walk can prove its history (" + current.HistorySyncFailureCode + ")"}
		}

		// Every failure column clears together: the CHECK ties the status to which of them are populated.
		updated := tx.Exec(`
			UPDATE `+table+`
			SET history_sync_status = 'pending',
			    history_sync_failure_code = NULL,
			    history_sync_failure_message = NULL,
			    history_sync_completed_at = NULL`+stamp+`
			WHERE id = ? AND history_sync_status = 'failed'
		`, request.WalletID)
		if updated.Error != nil {
			return fmt.Errorf("resume the wallet's history: %w", updated.Error)
		}
		if updated.RowsAffected != 1 {
			return errors.New("wallet history state changed concurrently")
		}
		// Cancel the failed generation's live jobs: claimed before the enrollment pass opens a fresh one,
		// they would fail the wallet again against the dead stream.
		cancelled := tx.Exec(`
			UPDATE history_backfill_jobs
			SET status = 'cancelled', completed_at = clock_timestamp(),
			    lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			    next_attempt_at = NULL,
			    last_error = 'superseded by a history resume', last_error_at = clock_timestamp()
			WHERE status NOT IN ('completed', 'failed', 'cancelled')
			  AND (deposit_wallet_id = ?
			       OR (deposit_wallet_id IS NULL
			           AND wallet_id IN (SELECT id FROM wallets WHERE meta_id = ?)))
		`, request.WalletID, request.WalletID)
		if cancelled.Error != nil {
			return fmt.Errorf("cancel the failed generation's live jobs: %w", cancelled.Error)
		}
		resumed = ResumedHistory{WalletID: request.WalletID, NetworkID: current.BlockchainID}
		resumed.DoorAnswer, err = recordDoorAudit(tx, door, person, auditEntry{
			Action: resumeHistoryAuditAction, TargetType: targetType, TargetID: request.WalletID.String(),
			Before: map[string]any{
				"history_sync_status":          "failed",
				"history_sync_failure_code":    current.HistorySyncFailureCode,
				"history_sync_failure_message": current.HistorySyncFailureMessage,
			},
			After: map[string]any{"history_sync_status": "pending"},
			Metadata: map[string]any{
				"blockchain_id": current.BlockchainID, "cancelled_jobs": cancelled.RowsAffected,
			},
		})
		return err
	})
	if err != nil {
		return ResumedHistory{}, err
	}
	return resumed, nil
}
