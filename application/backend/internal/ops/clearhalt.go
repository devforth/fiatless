// Package ops holds audited operator actions; each refuses rather than guesses when the state is unexpected.
package ops

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Why the Clear halt door refused.
const (
	NetworkNotHalted = "network_not_halted"
	ScannerLeaseHeld = "scanner_lease_held"

	clearHaltConsoleAction = "admin_console.scanners.clear_halt"
	clearHaltAuditAction   = "chain_sync_checkpoint.clear_halt"
)

type ClearHaltRequest struct {
	NetworkID uuid.UUID
	ConsoleDoor
}

type ClearHaltResult struct {
	NetworkID  uuid.UUID `json:"network_id"`
	HaltedAt   time.Time `json:"halted_at"`
	HaltReason string    `json:"halt_reason"`
	DoorAnswer
}

// A halt is terminal without this: lockLease requires halted_at IS NULL. It clears the network's live scanner, whose
// next claim reads the block again; spending resumes only once the scanner proves healthy (the spend gate needs a
// fresh checkpoint).
func ClearHalt(ctx context.Context, db *gorm.DB, request ClearHaltRequest) (ClearHaltResult, error) {
	door, err := request.ConsoleDoor.checked()
	if err != nil {
		return ClearHaltResult{}, err
	}
	if db == nil || request.NetworkID == uuid.Nil {
		return ClearHaltResult{}, fmt.Errorf("%w: a network is required", ErrInvalidConsoleDoor)
	}
	var result ClearHaltResult
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current struct {
			ID              uuid.UUID  `gorm:"column:id"`
			HaltedAt        *time.Time `gorm:"column:halted_at"`
			HaltReason      *string    `gorm:"column:halt_reason"`
			LastError       *string    `gorm:"column:last_error"`
			LeaseOwner      *string    `gorm:"column:lease_owner"`
			LeaseExpiresAt  *time.Time `gorm:"column:lease_expires_at"`
			LeaseStillAlive bool       `gorm:"column:lease_still_alive"`
		}
		// Locked for the transaction so the audit describes the replaced state; clock_timestamp() judges the lease.
		found := tx.Raw(`
			SELECT id, halted_at, halt_reason, last_error, lease_owner, lease_expires_at,
			       (lease_owner IS NOT NULL AND lease_expires_at > clock_timestamp()) AS lease_still_alive
			  FROM chain_sync_checkpoints
			 WHERE blockchain_id = ? AND stream ~ '^live:[a-z0-9-]+:canonical:v1$'
			   FOR UPDATE`, request.NetworkID).Scan(&current)
		if found.Error != nil {
			return fmt.Errorf("load the network's scanner: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return fmt.Errorf("%w: network %s has no scanner", ErrConsoleDoorNotFound, request.NetworkID)
		}
		person, err := consoleDoorActor(tx, clearHaltConsoleAction, request.NetworkID.String(), door,
			map[string]any{"reason": door.Reason}, clearHaltAuditAction)
		if err != nil {
			return err
		}
		if current.HaltedAt == nil {
			return &DoorRefusal{Code: NetworkNotHalted, Message: "the network's scanner is not halted"}
		}
		if current.LeaseStillAlive {
			return &DoorRefusal{Code: ScannerLeaseHeld, Message: fmt.Sprintf(
				"a scanner (%s) holds the network until %s; try again once it lets go", derefString(current.LeaseOwner),
				current.LeaseExpiresAt.UTC().Format(time.RFC3339))}
		}
		cleared := tx.Exec(`
			UPDATE chain_sync_checkpoints
			   SET halted_at = NULL, halt_reason = NULL, last_error = NULL, updated_at = clock_timestamp()
			 WHERE id = ? AND halted_at IS NOT NULL`, current.ID)
		if cleared.Error != nil {
			return fmt.Errorf("clear the halt: %w", cleared.Error)
		}
		if cleared.RowsAffected != 1 {
			return fmt.Errorf("the scanner changed while its halt was cleared: %d rows", cleared.RowsAffected)
		}
		// Same transaction as the clear, so the evidence cannot be lost while the effect survives.
		answer, err := recordDoorAudit(tx, door, person, auditEntry{
			Action: clearHaltAuditAction, TargetType: "chain_sync_checkpoint", TargetID: current.ID.String(),
			Before: map[string]any{
				"halted_at": current.HaltedAt, "halt_reason": current.HaltReason, "last_error": current.LastError,
			},
			After:    map[string]any{"halted_at": nil, "halt_reason": nil, "last_error": nil},
			Metadata: map[string]any{"blockchain_id": request.NetworkID.String()},
		})
		if err != nil {
			return err
		}
		result = ClearHaltResult{
			NetworkID: request.NetworkID, HaltedAt: current.HaltedAt.UTC(), HaltReason: derefString(current.HaltReason),
			DoorAnswer: answer,
		}
		return nil
	})
	if err != nil {
		return ClearHaltResult{}, err
	}
	return result, nil
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
