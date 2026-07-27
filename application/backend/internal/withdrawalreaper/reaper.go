// Package withdrawalreaper terminates withdrawals that can never make
// progress again.
//
// Every chain's outbound Claim requires `attempt_count < max_attempts`, and
// nothing marked the row when that stopped being true. An exhausted withdrawal
// therefore sat in `queued` forever: invisible to its own lane, indistinguishable
// from one waiting for its next attempt, and on Bitcoin still holding the coins
// its last attempt reserved.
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
//
// # Why only unsigned withdrawals
//
// A withdrawal that was never signed cannot pay anyone: there is no transaction
// to land, so `failed` is the whole truth and the row is safe to close. That is
// also the common exhaustion: a fee estimate that stays outside policy, a
// treasury that stays short, a signing that keeps refusing.
//
// A withdrawal that HAS a signed intent is a different question, and a
// chain-specific one. A signed Bitcoin transaction never expires, so it can
// confirm at any time and closing the row would orphan a real payment —
// settlement only claims broadcast and confirming. Tron, Solana and XRPL each
// have their own proof of unincludability (ref-block window, blockhash horizon,
// LastLedgerSequence against ingestion) and their own recovery lane that owns
// it. This reaper does not second-guess any of them; it leaves those rows for
// the lane that can actually prove the answer.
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

// TaskName is the loop's name, matched by the task-coverage check.
const TaskName = "withdrawal-attempt-exhaustion"
