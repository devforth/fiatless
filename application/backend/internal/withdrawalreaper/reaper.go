// Package withdrawalreaper fails queued withdrawals with exhausted attempts, which Claim would never pick up again.
package withdrawalreaper

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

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
		        -- During a recovery it may have paid after the restore's point: recovery-match-payout decides first.
		        AND `+sqlfrag.NoRecoveryHold+`
		        AND NOT EXISTS (
		                SELECT 1
		                  FROM signed_transaction_intents AS intent
		                 WHERE intent.withdrawal_id = candidate.id
		            )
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
			_, err := s.FailExhausted(ctx, config.NetworkIDs, config.BatchSize)
			return err
		},
	}
}

const TaskName = "withdrawal-attempt-exhaustion"
