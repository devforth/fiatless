// Package withdrawalreaper closes what no lane would touch again: queued withdrawals with exhausted attempts, and the
// open cases of ended ones.
package withdrawalreaper

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
)

// Surfaced to API callers: keep it a stable code.
const FailureCode = "attempts_exhausted"

var ErrInvalidStore = errors.New("invalid withdrawal reaper store")

type Store struct{ db *gorm.DB }

func NewStore(db *gorm.DB) (*Store, error) {
	if db == nil {
		return nil, ErrInvalidStore
	}
	return &Store{db: db}, nil
}

// Only unsigned withdrawals: a signed one may still land and has its own chain-specific recovery lane. Every lane
// requeues an unsigned payout's last attempt, so this is its one exit; last_error keeps why that attempt ended.
func (s *Store) FailExhausted(
	ctx context.Context, networkIDs []uuid.UUID, limit int,
) (int, error) {
	if s == nil || s.db == nil || ctx == nil || len(networkIDs) == 0 {
		return 0, ErrInvalidStore
	}
	if limit <= 0 {
		limit = 50
	}
	result := s.db.WithContext(ctx).Exec(`
		UPDATE withdrawals
		   SET status = 'failed',
		       failure_code = ?,
		       failure_message = 'every delivery attempt was spent before a transaction was signed',
		       last_error = COALESCE(last_error, ?), last_error_at = COALESCE(last_error_at, clock_timestamp()),
		       next_attempt_at = NULL,
		       completed_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id IN (
		     SELECT candidate.id
		       FROM withdrawals AS candidate
		      WHERE candidate.blockchain_id IN ?
		        AND candidate.status = 'queued'
		        AND candidate.attempt_count >= candidate.max_attempts
		        AND candidate.next_attempt_at <= clock_timestamp()
		        -- During a recovery it may have paid after the restore's point: the accept sends it to approval.
		        AND `+sqlfrag.NoRecoveryHold+`
		        AND NOT EXISTS (
		                SELECT 1
		                  FROM signed_transaction_intents AS intent
		                 WHERE intent.withdrawal_id = candidate.id
		            )
		        -- The schema refuses to fail any other, and one refusal would undo the whole batch.
		        AND public.payout_can_land_no_more(candidate.id)
		        -- One a transaction may have paid already waits for a person.
		        AND `+sqlfrag.NoRepeatHold("candidate")+`
		      ORDER BY candidate.next_attempt_at
		      LIMIT ?
		        FOR UPDATE SKIP LOCKED
		 )
	`, FailureCode, FailureCode, networkIDs, limit)
	if result.Error != nil {
		return 0, fmt.Errorf("fail exhausted withdrawals: %w", result.Error)
	}
	return int(result.RowsAffected), nil
}

// The reason on the cases CancelEndedCases closes.
const EndedCaseCode = "payout_ended"

// Cancels the open cases of ended withdrawals, on every network: nobody has work left on one. A running case is its
// worker's, and is cancelled once that worker lets go.
func (s *Store) CancelEndedCases(ctx context.Context, limit int) (int, error) {
	if s == nil || s.db == nil || ctx == nil {
		return 0, ErrInvalidStore
	}
	if limit <= 0 {
		limit = 50
	}
	var cancelled []uuid.UUID
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ended []struct {
			ID           uuid.UUID
			BlockchainID uuid.UUID
			WithdrawalID uuid.UUID
			Status       string
			EndedAs      string
		}
		if err := tx.Raw(`
			SELECT open_case.id, open_case.blockchain_id, open_case.withdrawal_id, open_case.status, ended.status AS ended_as
			  FROM outbound_reconciliation_cases AS open_case
			  JOIN withdrawals AS ended ON ended.id = open_case.withdrawal_id
			 WHERE open_case.status IN ('pending', 'retry', 'operator_attention')
			   AND ended.status IN ('confirmed', 'failed')
			 LIMIT ?
			   FOR UPDATE OF open_case SKIP LOCKED`, limit).Scan(&ended).Error; err != nil {
			return fmt.Errorf("find the open cases of ended withdrawals: %w", err)
		}
		for _, open := range ended {
			audit, _, err := repositories.RecordAudit(tx, models.AuditActorTypeSystem, TaskName,
				"outbound_reconciliation_case.cancelled", "outbound_reconciliation_case", open.ID.String(),
				map[string]any{"status": open.Status},
				map[string]any{"status": "cancelled", "resolution_code": EndedCaseCode},
				map[string]any{"blockchain_id": open.BlockchainID.String(), "withdrawal_id": open.WithdrawalID.String(),
					"withdrawal_status": open.EndedAs})
			if err != nil {
				return err
			}
			if err := tx.Exec(`
				UPDATE outbound_reconciliation_cases
				   SET status = 'cancelled', next_attempt_at = NULL, resolution_code = ?, resolution_actor_id = ?,
				       resolution_audit_event_id = ?, resolved_at = clock_timestamp(), updated_at = clock_timestamp()
				 WHERE id = ?`, EndedCaseCode, TaskName, audit, open.ID).Error; err != nil {
				return fmt.Errorf("cancel the case of an ended withdrawal: %w", err)
			}
			cancelled = append(cancelled, open.ID)
		}
		return quarantine.End(tx, quarantine.Reconciliation, cancelled...)
	})
	if err != nil {
		return 0, err
	}
	return len(cancelled), nil
}

type Config struct {
	NetworkIDs   []uuid.UUID
	PollInterval time.Duration
	BatchSize    int
}

func (s *Store) Task(config Config) tasks.Task {
	interval := config.PollInterval
	if interval <= 0 {
		interval = time.Minute
	}
	return tasks.Task{
		Name:       TaskName,
		Timeout:    interval,
		CycleDelay: &interval,
		Do: func(ctx context.Context) error {
			_, failed := s.FailExhausted(ctx, config.NetworkIDs, config.BatchSize)
			_, cancelled := s.CancelEndedCases(ctx, config.BatchSize)
			return errors.Join(failed, cancelled)
		},
	}
}

const TaskName = "withdrawal-attempt-exhaustion"
