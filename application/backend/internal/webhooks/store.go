package webhooks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	// Retry backoff is exponential and capped, so a long outage costs a bounded
	// number of attempts rather than a hot loop.
	retryBaseDelay = 10 * time.Second
	retryMaxDelay  = 6 * time.Hour

	maxLeaseDuration = 5 * time.Minute
)

var (
	ErrNoDelivery      = errors.New("no ready webhook delivery")
	ErrDeliveryLost    = errors.New("webhook delivery lease lost")
	ErrInvalidDelivery = errors.New("invalid webhook delivery request")
)

// Store owns the durable delivery ledger. It performs no network I/O.
type Store struct{ db *gorm.DB }

func NewStore(db *gorm.DB) (*Store, error) {
	if db == nil {
		return nil, ErrInvalidDelivery
	}
	return &Store{db: db}, nil
}

// FanOut turns unpublished outbox events into per-endpoint deliveries and marks
// each event published in the same transaction. Publishing means "every active
// endpoint now has a durable delivery row", never "the network was reached".
//
// An event for a project with no active endpoint is still published, so the
// outbox cannot grow without bound when nobody is listening.
func (s *Store) FanOut(ctx context.Context, limit int) (int, error) {
	if s == nil || s.db == nil || ctx == nil || limit <= 0 || limit > 1000 {
		return 0, ErrInvalidDelivery
	}
	published := 0
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var events []struct {
			ID        uuid.UUID  `gorm:"column:id"`
			ProjectID *uuid.UUID `gorm:"column:project_id"`
		}
		if err := tx.Raw(`
			SELECT id, project_id
			  FROM outbox_events
			 WHERE published_at IS NULL
			   AND available_at <= clock_timestamp()
			 ORDER BY occurred_at, id
			 LIMIT ?
			 FOR UPDATE SKIP LOCKED
		`, limit).Scan(&events).Error; err != nil {
			return fmt.Errorf("load unpublished outbox events: %w", err)
		}
		for _, event := range events {
			if event.ProjectID != nil {
				if err := tx.Exec(`
					INSERT INTO webhook_deliveries (
						id, outbox_event_id, webhook_endpoint_id, project_id,
						status, attempt_count, next_attempt_at,
						replay_generation, created_at, updated_at
					)
					SELECT gen_random_uuid(), ?, endpoint.id, endpoint.project_id,
					       'pending', 0, db_time.now, 0, db_time.now, db_time.now
					  FROM webhook_endpoints AS endpoint
					 CROSS JOIN (SELECT clock_timestamp() AS now) AS db_time
					 WHERE endpoint.project_id = ?
					   AND endpoint.status = 'active'
					-- Fan-out always writes generation 0, so this stays the same
					-- deduplication it was before manual replay existed
					-- (migration 78 widened the identity).
					ON CONFLICT (outbox_event_id, webhook_endpoint_id, replay_generation)
					DO NOTHING
				`, event.ID, *event.ProjectID).Error; err != nil {
					return fmt.Errorf("fan out webhook deliveries: %w", err)
				}
			}
			if err := tx.Exec(`
				UPDATE outbox_events
				   SET published_at = clock_timestamp(),
				       lease_owner = NULL, lease_acquired_at = NULL,
				       lease_expires_at = NULL
				 WHERE id = ? AND published_at IS NULL
			`, event.ID).Error; err != nil {
				return fmt.Errorf("publish outbox event: %w", err)
			}
			published++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return published, nil
}

// Claim is one delivery leased for exactly one attempt.
type Claim struct {
	DeliveryID    uuid.UUID
	EndpointID    uuid.UUID
	ProjectID     uuid.UUID
	URL           string
	SecretVersion int
	FencingToken  int64
	AttemptCount  int
	MaxAttempts   int

	EventID       uuid.UUID
	EventType     string
	AggregateType string
	AggregateID   string
	SchemaVersion int
	OccurredAt    time.Time
	Payload       []byte
}

// ClaimNext leases one due delivery. The claim advances the fence and the
// attempt exactly once, so a second replica cannot deliver the same attempt.
// Expired leases are reclaimed by returning them to pending first.
func (s *Store) ClaimNext(
	ctx context.Context,
	owner string,
	leaseDuration time.Duration,
) (*Claim, error) {
	owner = strings.TrimSpace(owner)
	if s == nil || s.db == nil || ctx == nil || owner == "" ||
		len(owner) > 255 || leaseDuration <= 0 ||
		leaseDuration > maxLeaseDuration {
		return nil, ErrInvalidDelivery
	}

	var claim Claim
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Return expired in-flight attempts to the queue first; their outcome is
		// unknown, and at-least-once delivery prefers a duplicate to a loss.
		if err := tx.Exec(`
			UPDATE webhook_deliveries
			   SET status = 'pending', next_attempt_at = clock_timestamp(),
			       lease_owner = NULL, lease_acquired_at = NULL,
			       lease_expires_at = NULL,
			       last_error_code = 'delivery_lease_expired',
			       updated_at = clock_timestamp()
			 WHERE status = 'delivering'
			   AND lease_expires_at <= clock_timestamp()
		`).Error; err != nil {
			return fmt.Errorf("recover expired webhook deliveries: %w", err)
		}

		var due struct {
			ID uuid.UUID `gorm:"column:id"`
		}
		result := tx.Raw(`
			SELECT delivery.id
			  FROM webhook_deliveries AS delivery
			  JOIN webhook_endpoints AS endpoint
			    ON endpoint.id = delivery.webhook_endpoint_id
			   AND endpoint.status = 'active'
			 WHERE delivery.status = 'pending'
			   AND delivery.next_attempt_at <= clock_timestamp()
			   AND delivery.attempt_count < delivery.max_attempts
			 ORDER BY delivery.next_attempt_at, delivery.created_at, delivery.id
			 LIMIT 1
			 FOR UPDATE OF delivery SKIP LOCKED
		`).Scan(&due)
		if result.Error != nil {
			return fmt.Errorf("find ready webhook delivery: %w", result.Error)
		}
		if result.RowsAffected == 0 {
			return ErrNoDelivery
		}

		claimed := tx.Exec(`
			WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
			UPDATE webhook_deliveries AS delivery
			   SET status = 'delivering',
			       attempt_count = delivery.attempt_count + 1,
			       lease_fencing_token = delivery.lease_fencing_token + 1,
			       lease_owner = ?, lease_acquired_at = db_time.now,
			       lease_expires_at = db_time.now + (? * INTERVAL '1 microsecond'),
			       last_attempt_at = db_time.now, next_attempt_at = NULL,
			       updated_at = db_time.now
			  FROM db_time
			 WHERE delivery.id = ? AND delivery.status = 'pending'
		`, owner, leaseDuration.Microseconds(), due.ID)
		if claimed.Error != nil {
			return fmt.Errorf("claim webhook delivery: %w", claimed.Error)
		}
		if claimed.RowsAffected != 1 {
			return ErrDeliveryLost
		}

		loaded := tx.Raw(`
			SELECT delivery.id AS delivery_id, delivery.webhook_endpoint_id AS endpoint_id,
			       delivery.project_id, endpoint.url, endpoint.secret_version,
			       delivery.lease_fencing_token AS fencing_token,
			       delivery.attempt_count, delivery.max_attempts,
			       event.id AS event_id, event.event_type, event.aggregate_type,
			       event.aggregate_id, event.schema_version, event.occurred_at,
			       event.payload::text AS payload
			  FROM webhook_deliveries AS delivery
			  JOIN webhook_endpoints AS endpoint
			    ON endpoint.id = delivery.webhook_endpoint_id
			  JOIN outbox_events AS event
			    ON event.id = delivery.outbox_event_id
			 WHERE delivery.id = ?
		`, due.ID).Scan(&claim)
		if loaded.Error != nil {
			return fmt.Errorf("load claimed webhook delivery: %w", loaded.Error)
		}
		if loaded.RowsAffected != 1 || claim.DeliveryID == uuid.Nil {
			return ErrDeliveryLost
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrNoDelivery) {
			return nil, ErrNoDelivery
		}
		return nil, err
	}
	return &claim, nil
}

// MarkDelivered records the only success path.
func (s *Store) MarkDelivered(
	ctx context.Context,
	claim Claim,
	statusCode int,
) error {
	if s == nil || s.db == nil || ctx == nil ||
		statusCode < 100 || statusCode > 599 {
		return ErrInvalidDelivery
	}
	result := s.db.WithContext(ctx).Exec(`
		UPDATE webhook_deliveries
		   SET status = 'delivered', last_status_code = ?,
		       last_error_code = NULL,
		       delivered_at = clock_timestamp(),
		       terminal_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL,
		       lease_expires_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'delivering'
		   AND lease_fencing_token = ?
	`, statusCode, claim.DeliveryID, claim.FencingToken)
	if result.Error != nil {
		return fmt.Errorf("record delivered webhook: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrDeliveryLost
	}
	return nil
}

// MarkAttemptFailed reschedules with capped exponential backoff, or
// dead-letters once the bounded attempts are exhausted. Endpoint response
// bodies are never stored; only a status code and a bounded safe code.
func (s *Store) MarkAttemptFailed(
	ctx context.Context,
	claim Claim,
	statusCode int,
	safeErrorCode string,
) error {
	if s == nil || s.db == nil || ctx == nil || !validSafeCode(safeErrorCode) {
		return ErrInvalidDelivery
	}
	var code *int
	if statusCode >= 100 && statusCode <= 599 {
		code = &statusCode
	}
	if claim.AttemptCount >= claim.MaxAttempts {
		result := s.db.WithContext(ctx).Exec(`
			UPDATE webhook_deliveries
			   SET status = 'failed', last_status_code = ?, last_error_code = ?,
			       terminal_at = clock_timestamp(),
			       lease_owner = NULL, lease_acquired_at = NULL,
			       lease_expires_at = NULL, updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'delivering'
			   AND lease_fencing_token = ?
		`, code, safeErrorCode, claim.DeliveryID, claim.FencingToken)
		if result.Error != nil {
			return fmt.Errorf("dead-letter webhook delivery: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrDeliveryLost
		}
		return nil
	}

	result := s.db.WithContext(ctx).Exec(`
		UPDATE webhook_deliveries
		   SET status = 'pending', last_status_code = ?, last_error_code = ?,
		       next_attempt_at =
		           clock_timestamp() + (? * INTERVAL '1 microsecond'),
		       lease_owner = NULL, lease_acquired_at = NULL,
		       lease_expires_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'delivering'
		   AND lease_fencing_token = ?
	`, code, safeErrorCode, RetryDelay(claim.AttemptCount).Microseconds(),
		claim.DeliveryID, claim.FencingToken)
	if result.Error != nil {
		return fmt.Errorf("reschedule webhook delivery: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrDeliveryLost
	}
	return nil
}

// MarkPermanentlyFailed dead-letters a delivery regardless of how many
// attempts remain, recording the endpoint's actual status code.
//
// It exists for responses that make retrying meaningless — HTTP 410, where the
// endpoint has stated it is gone forever. Routing those through
// MarkAttemptFailed cannot work: its terminal decision reads the attempt
// count, and no argument can override that.
func (s *Store) MarkPermanentlyFailed(
	ctx context.Context,
	claim Claim,
	statusCode int,
	safeErrorCode string,
) error {
	if s == nil || s.db == nil || ctx == nil || !validSafeCode(safeErrorCode) {
		return ErrInvalidDelivery
	}
	var code *int
	if statusCode >= 100 && statusCode <= 599 {
		code = &statusCode
	}
	result := s.db.WithContext(ctx).Exec(`
		UPDATE webhook_deliveries
		   SET status = 'failed', last_status_code = ?, last_error_code = ?,
		       terminal_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL,
		       lease_expires_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'delivering'
		   AND lease_fencing_token = ?
	`, code, safeErrorCode, claim.DeliveryID, claim.FencingToken)
	if result.Error != nil {
		return fmt.Errorf("dead-letter webhook delivery: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrDeliveryLost
	}
	return nil
}

// RetryDelay is the capped exponential backoff for the attempt just made.
func RetryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := retryBaseDelay
	for index := 1; index < attempt; index++ {
		delay *= 2
		if delay >= retryMaxDelay {
			return retryMaxDelay
		}
	}
	return delay
}

func validSafeCode(value string) bool {
	if value == "" || len(value) > 100 || value[0] < 'a' || value[0] > 'z' {
		return false
	}
	for _, character := range value {
		if (character >= 'a' && character <= 'z') ||
			(character >= '0' && character <= '9') || character == '_' {
			continue
		}
		return false
	}
	return true
}
