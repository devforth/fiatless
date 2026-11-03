// Package ops holds audited operator actions; each refuses rather than guesses when the state is unexpected.
package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var ErrNotHalted = errors.New("checkpoint is not halted")

var ErrLeaseHeld = errors.New("checkpoint lease is still held by a running scanner")

type ClearHaltRequest struct {
	CheckpointID uuid.UUID
	Operator     string
	Reason       string
}

type ClearHaltResult struct {
	CheckpointID uuid.UUID
	BlockchainID uuid.UUID
	HaltedAt     time.Time
	HaltReason   string
	LastError    string
	AuditEventID uuid.UUID
}

// A halt is terminal without this: lockLease requires halted_at IS NULL.
// Spending resumes only once the scanner proves healthy: the spend gate needs a fresh checkpoint.
func ClearHalt(ctx context.Context, db *gorm.DB, request ClearHaltRequest) (ClearHaltResult, error) {
	var result ClearHaltResult
	if db == nil || ctx == nil {
		return result, errors.New("clear halt requires a database and context")
	}
	if request.CheckpointID == uuid.Nil {
		return result, errors.New("clear halt requires a checkpoint id")
	}
	if strings.TrimSpace(request.Operator) == "" || strings.TrimSpace(request.Reason) == "" {
		return result, errors.New("clear halt requires both an operator and a reason")
	}
	request.Operator, request.Reason = strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if refusal := auditTextRefusal(request.Operator, request.Reason, 200); refusal != "" {
		return result, errors.New("clear halt: " + refusal)
	}

	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current struct {
			ID              uuid.UUID  `gorm:"column:id"`
			BlockchainID    uuid.UUID  `gorm:"column:blockchain_id"`
			HaltedAt        *time.Time `gorm:"column:halted_at"`
			HaltReason      *string    `gorm:"column:halt_reason"`
			LastError       *string    `gorm:"column:last_error"`
			LeaseOwner      *string    `gorm:"column:lease_owner"`
			LeaseExpiresAt  *time.Time `gorm:"column:lease_expires_at"`
			LeaseStillAlive bool       `gorm:"column:lease_still_alive"`
		}
		// Locked for the transaction so the audit describes the replaced state; clock_timestamp() judges the lease.
		found := tx.Raw(`
			SELECT id, blockchain_id, halted_at, halt_reason, last_error,
			       lease_owner, lease_expires_at,
			       (lease_owner IS NOT NULL AND lease_expires_at > clock_timestamp())
			           AS lease_still_alive
			  FROM chain_sync_checkpoints
			 WHERE id = ?
			   FOR UPDATE
		`, request.CheckpointID).Scan(&current)
		if found.Error != nil {
			return fmt.Errorf("load checkpoint: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return fmt.Errorf("checkpoint %s does not exist", request.CheckpointID)
		}
		if current.HaltedAt == nil {
			return fmt.Errorf("%w: %s", ErrNotHalted, request.CheckpointID)
		}
		if current.LeaseStillAlive {
			return fmt.Errorf("%w: %s holds it until %s", ErrLeaseHeld,
				derefString(current.LeaseOwner), current.LeaseExpiresAt)
		}

		cleared := tx.Exec(`
			UPDATE chain_sync_checkpoints
			   SET halted_at = NULL, halt_reason = NULL, last_error = NULL,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND halted_at IS NOT NULL
		`, request.CheckpointID)
		if cleared.Error != nil {
			return fmt.Errorf("clear halt: %w", cleared.Error)
		}
		if cleared.RowsAffected != 1 {
			return fmt.Errorf("%w: %s", ErrNotHalted, request.CheckpointID)
		}

		// Same transaction as the clear, so the evidence cannot be lost while the effect survives.
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator:   request.Operator,
			Action:     "chain_sync_checkpoint.clear_halt",
			TargetType: "chain_sync_checkpoint",
			TargetID:   request.CheckpointID.String(),
			Before: map[string]any{
				"halted_at": current.HaltedAt, "halt_reason": current.HaltReason, "last_error": current.LastError,
			},
			After:    map[string]any{"halted_at": nil, "halt_reason": nil, "last_error": nil},
			Metadata: map[string]any{"reason": request.Reason, "blockchain_id": current.BlockchainID.String()},
		})
		if err != nil {
			return err
		}

		result = ClearHaltResult{
			CheckpointID: current.ID,
			BlockchainID: current.BlockchainID,
			HaltedAt:     *current.HaltedAt,
			HaltReason:   derefString(current.HaltReason),
			LastError:    derefString(current.LastError),
			AuditEventID: auditID,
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
