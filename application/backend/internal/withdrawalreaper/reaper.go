// Package withdrawalreaper terminates withdrawals that can never make
// progress again: every outbound Claim requires attempt_count <
// max_attempts, so an exhausted withdrawal would otherwise sit in `queued`
// forever, indistinguishable from one waiting for its next attempt.
package withdrawalreaper

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/tasks"
)

// FailureCode is what a reaped withdrawal records. It is a code, not a
// sentence: the column is surfaced to API callers.
const FailureCode = "attempts_exhausted"

var ErrInvalidStore = errors.New("invalid withdrawal reaper store")

type Store struct{ db *gorm.DB }

func NewStore(db *gorm.DB) (*Store, error) {
	if db == nil {
		return nil, ErrInvalidStore
	}
	return &Store{db: db}, nil
}

// FailExhausted marks spent withdrawals failed and reports how many it took.
// Only unsigned withdrawals: with no transaction to land, `failed` is the
// whole truth. A signed one is chain-specific: a signed Bitcoin transaction
// never expires, and Tron, Solana and XRPL each have their own
// unincludability proof and recovery lane, which this reaper leaves alone.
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
		       failure_retryable = false,
		       last_error = ?, last_error_at = clock_timestamp(),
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

// Config is the lane's schedule.
type Config struct {
	NetworkIDs   []uuid.UUID
	PollInterval time.Duration
	BatchSize    int
}

// Task is the single loop this lane schedules.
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

// TaskName is the loop's scheduler name.
const TaskName = "withdrawal-attempt-exhaustion"
