// Package ops holds authorized operator actions: the small set of state
// changes a human must be able to make on a running deployment, each one
// leaving audit evidence behind.
//
// They live outside the request path deliberately. Nothing here may be reached
// by an API caller, and every action refuses rather than guesses when the
// state it finds is not the state it was asked to repair.
package ops

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ErrNotHalted reports that the checkpoint is already running. It is a refusal
// rather than a no-op success: an operator clearing a halt they did not
// diagnose should learn that the halt they were told about is not there.
var ErrNotHalted = errors.New("checkpoint is not halted")

// ErrLeaseHeld reports that a scanner still holds the row. Clearing under a
// live lease would race the process that owns the checkpoint.
var ErrLeaseHeld = errors.New("checkpoint lease is still held by a running scanner")

// ClearHaltRequest identifies the checkpoint and the human accountable for the
// change. Both operator and reason are mandatory: the audit row is the only
// record of why a chain was restarted.
type ClearHaltRequest struct {
	CheckpointID uuid.UUID
	Operator     string
	Reason       string
}

// ClearHaltResult describes what was actually cleared, so the caller can print
// the halt the operator just discarded rather than a bare "ok".
type ClearHaltResult struct {
	CheckpointID uuid.UUID
	BlockchainID uuid.UUID
	HaltedAt     time.Time
	HaltReason   string
	LastError    string
	AuditEventID uuid.UUID
}

// ClearHalt returns a halted canonical scanner to service.
//
// A halt is terminal without this: the scanner clears halted_at only through
// updateCheckpointSuccess, which runs after lockLease, and lockLease requires
// halted_at IS NULL. The claim query excludes halted rows too. So a halted
// chain can never scan again, and never scanning is exactly what stops it
// clearing its own halt — the whole chain stays frozen until a human
// intervenes, with no supported way to intervene.
//
// Clearing the halt does NOT reopen spending on its own: the canonical spend
// gate additionally requires a fresh, non-stale, sufficiently advanced
// checkpoint (migrations 15 and 31 say so in the constraint itself). Money
// admission resumes only once the scanner has proven itself healthy again,
// which is the property that makes this action safe to hand to an operator.
func ClearHalt(ctx context.Context, db *gorm.DB, request ClearHaltRequest) (ClearHaltResult, error) {
	var result ClearHaltResult
	if db == nil || ctx == nil {
		return result, errors.New("clear halt requires a database and context")
	}
	if request.CheckpointID == uuid.Nil {
		return result, errors.New("clear halt requires a checkpoint id")
	}
	if trimmed(request.Operator) == "" || trimmed(request.Reason) == "" {
		return result, errors.New("clear halt requires both an operator and a reason")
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
		// Locked for the whole transaction so the audit row describes the state
		// that was actually replaced, and clock_timestamp() answers whether the
		// lease is live — the app's clock has no standing here.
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

		auditID := uuid.New()
		// Same transaction as the clear: evidence that can be lost while the
		// effect survives is not evidence.
		recorded := tx.Exec(`
			INSERT INTO audit_events (
				id, actor_type, actor_id, action, target_type, target_id,
				before_state, after_state, metadata, occurred_at
			) VALUES (
				?, 'admin_user', ?, 'chain_sync_checkpoint.clear_halt',
				'chain_sync_checkpoint', ?,
				jsonb_build_object(
					'halted_at', ?::timestamptz,
					'halt_reason', ?::text,
					'last_error', ?::text
				),
				jsonb_build_object('halted_at', NULL, 'halt_reason', NULL, 'last_error', NULL),
				jsonb_build_object('reason', ?::text, 'blockchain_id', ?::text),
				clock_timestamp()
			)
		`, auditID, request.Operator, request.CheckpointID.String(),
			current.HaltedAt, current.HaltReason, current.LastError,
			request.Reason, current.BlockchainID.String())
		if recorded.Error != nil {
			return fmt.Errorf("record audit event: %w", recorded.Error)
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

func trimmed(value string) string {
	start, end := 0, len(value)
	for start < end && (value[start] == ' ' || value[start] == '\t' || value[start] == '\n') {
		start++
	}
	for end > start && (value[end-1] == ' ' || value[end-1] == '\t' || value[end-1] == '\n') {
		end--
	}
	return value[start:end]
}
