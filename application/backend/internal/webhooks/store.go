package webhooks

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/sqlfrag"
)

const (
	retryBaseDelay = 10 * time.Second
	retryMaxDelay  = 6 * time.Hour

	maxLeaseDuration = 5 * time.Minute
	maxClaimBatch    = 100

	expireBatch = 1000
)

// How long a delivery is kept after it ends, so a merchant can replay a dead letter; protect_webhook_delivery()
// refuses to delete one sooner.
const ReplayWindow = 30 * 24 * time.Hour

var (
	ErrDeliveryLost    = errors.New("webhook delivery lease lost")
	ErrInvalidDelivery = errors.New("invalid webhook delivery request")
)

type Store struct{ db *gorm.DB }

func NewStore(db *gorm.DB) (*Store, error) {
	if db == nil {
		return nil, ErrInvalidDelivery
	}
	return &Store{db: db}, nil
}

// A payment seen before it confirms; an outcome of its payment the endpoint receives supersedes it.
const DetectedEvent = "transaction.detected"

// What an endpoint may choose to receive, in the catalog's order: every documented type but TestEvent.
var EventTypes = []string{
	"wallet.deposit_credited",
	DetectedEvent, "transaction.confirmed", "transaction.reverted",
	"payout.queued", "payout.broadcast", "payout.confirming", "payout.confirmed", "payout.failed",
	"payout.reorg_detected", "payout.reorg_resolved",
}

// Sent to one endpoint on request, whatever it chose; written published, so FanOut never sees it.
const TestEvent, TestEventAggregate = "endpoint.test", "webhook_endpoint"

// A merchant receives these aggregates' events and no others (treasury, sweeps).
func Delivered(aggregateType string) bool {
	switch aggregateType {
	case "deposit_wallet", "chain_transaction", "withdrawal":
		return true
	}
	return false
}

// Published means every active endpoint has a delivery row, not that the network was reached.
func (s *Store) FanOut(ctx context.Context, limit int) (int, error) {
	if s == nil || s.db == nil || ctx == nil || limit <= 0 || limit > 1000 {
		return 0, ErrInvalidDelivery
	}
	published := 0
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var events []struct {
			ID            uuid.UUID `gorm:"column:id"`
			AggregateType string    `gorm:"column:aggregate_type"`
			EventType     string    `gorm:"column:event_type"`
		}
		// Statistics taken before a burst see few unpublished events, and sorting them all made each batch read every one.
		if err := tx.Exec(`SET LOCAL enable_sort = off`).Error; err != nil {
			return fmt.Errorf("plan the outbox claim: %w", err)
		}
		// The ready index's order.
		if err := tx.Raw(`
			SELECT id, aggregate_type, event_type
			  FROM outbox_events
			 WHERE published_at IS NULL
			   AND available_at <= clock_timestamp()
			 ORDER BY available_at, created_at, id
			 LIMIT ?
			 FOR UPDATE SKIP LOCKED
		`, limit).Scan(&events).Error; err != nil {
			return fmt.Errorf("load unpublished outbox events: %w", err)
		}
		if len(events) == 0 {
			return nil
		}
		all := make([]string, 0, len(events))
		var delivered, types []string
		for _, event := range events {
			all = append(all, event.ID.String())
			if Delivered(event.AggregateType) {
				delivered, types = append(delivered, event.ID.String()), append(types, event.EventType)
			}
		}
		// A microsecond apart in the batch's order, so each endpoint's claims still go oldest first. An endpoint gets
		// the types it chose; one that chose none gets every type.
		if err := tx.Exec(`
			INSERT INTO webhook_deliveries (
				id, outbox_event_id, webhook_endpoint_id,
				status, attempt_count, next_attempt_at,
				replay_generation, created_at, updated_at
			)
			SELECT gen_random_uuid(), event.id, endpoint.id,
			       'pending', 0, stamp.at, 0, stamp.at, stamp.at
			  FROM unnest(?::uuid[], ?::text[]) WITH ORDINALITY AS event (id, type, position)
			 CROSS JOIN (SELECT clock_timestamp() AS now) AS db_time
			 CROSS JOIN LATERAL (SELECT db_time.now + event.position * interval '1 microsecond' AS at) AS stamp
			 CROSS JOIN webhook_endpoints AS endpoint
			 WHERE endpoint.status = 'active'
			   AND (endpoint.events IS NULL OR event.type = ANY (endpoint.events))
			-- Fan-out always writes generation 0, so this stays the same
			-- deduplication it was before manual replay existed
			-- (migration 78 widened the identity).
			ON CONFLICT (outbox_event_id, webhook_endpoint_id, replay_generation)
			DO NOTHING
		`, "{"+strings.Join(delivered, ",")+"}", sqlfrag.TextArray(types)).Error; err != nil {
			return fmt.Errorf("fan out webhook deliveries: %w", err)
		}
		if err := tx.Exec(`
			UPDATE outbox_events
			   SET published_at = clock_timestamp(),
			       lease_owner = NULL, lease_acquired_at = NULL,
			       lease_expires_at = NULL
			 WHERE id = ANY (?::uuid[]) AND published_at IS NULL
		`, "{"+strings.Join(all, ",")+"}").Error; err != nil {
			return fmt.Errorf("publish outbox events: %w", err)
		}
		published = len(events)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return published, nil
}

type Claim struct {
	DeliveryID    uuid.UUID
	EndpointID    uuid.UUID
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
	// A detection its payment's confirmation or revert came after, ended by the claim: never sent.
	Superseded bool
	// An outcome whose payment's older detection another replica is sending to this endpoint: it waits for that.
	Held bool
}

// At-least-once delivery prefers a duplicate to a loss. A lease that expired on the last attempt dead-letters, where
// replay reaches it; left pending it could never be claimed again.
func (s *Store) RecoverExpired(ctx context.Context) error {
	if s == nil || s.db == nil || ctx == nil {
		return ErrInvalidDelivery
	}
	if err := s.db.WithContext(ctx).Exec(`
		UPDATE webhook_deliveries
		   SET status = CASE WHEN attempt_count < max_attempts THEN 'pending' ELSE 'failed' END,
		       next_attempt_at = CASE WHEN attempt_count < max_attempts THEN clock_timestamp() END,
		       terminal_at = CASE WHEN attempt_count < max_attempts THEN NULL ELSE clock_timestamp() END,
		       lease_owner = NULL, lease_acquired_at = NULL,
		       lease_expires_at = NULL,
		       last_error_code = 'delivery_lease_expired',
		       updated_at = clock_timestamp()
		 WHERE status = 'delivering'
		   AND lease_expires_at <= clock_timestamp()
	`).Error; err != nil {
		return fmt.Errorf("recover expired webhook deliveries: %w", err)
	}
	return nil
}

// Up to a batch of deliveries that ended before the replay window, oldest first; one a replay names stays until
// that replay goes. The failed and superseded totals keep counting them.
func (s *Store) Expire(ctx context.Context) (int64, error) {
	if s == nil || s.db == nil || ctx == nil {
		return 0, ErrInvalidDelivery
	}
	// The cutoff is read once, so the index stops at it; compared row by row it walked every younger delivery.
	result := s.db.WithContext(ctx).Exec(`
		DELETE FROM webhook_deliveries
		 WHERE id IN (
		       SELECT ended.id FROM webhook_deliveries AS ended
		        WHERE ended.terminal_at < (SELECT clock_timestamp() - (? * INTERVAL '1 microsecond'))
		          AND NOT EXISTS (SELECT 1 FROM webhook_deliveries AS replay
		                           WHERE replay.replayed_from_delivery_id = ended.id)
		        ORDER BY ended.terminal_at
		        LIMIT `+strconv.Itoa(expireBatch)+`
		        FOR UPDATE SKIP LOCKED)
	`, ReplayWindow.Microseconds())
	if result.Error != nil {
		return 0, fmt.Errorf("expire webhook deliveries past the replay window: %w", result.Error)
	}
	return result.RowsAffected, nil
}

func (s *Store) ActiveEndpoints(ctx context.Context) ([]uuid.UUID, error) {
	if s == nil || s.db == nil || ctx == nil {
		return nil, ErrInvalidDelivery
	}
	var endpoints []uuid.UUID
	if err := s.db.WithContext(ctx).Raw(
		`SELECT id FROM webhook_endpoints WHERE status = 'active' ORDER BY id`,
	).Scan(&endpoints).Error; err != nil {
		return nil, fmt.Errorf("list active webhook endpoints: %w", err)
	}
	return endpoints, nil
}

// Up to limit of one endpoint's due deliveries, oldest first, each leased to owner; none once it is disabled.
func (s *Store) ClaimDue(
	ctx context.Context,
	owner string,
	leaseDuration time.Duration,
	endpointID uuid.UUID,
	limit int,
) ([]Claim, error) {
	owner = strings.TrimSpace(owner)
	if s == nil || s.db == nil || ctx == nil || owner == "" ||
		len(owner) > 255 || leaseDuration <= 0 ||
		leaseDuration > maxLeaseDuration || endpointID == uuid.Nil ||
		limit <= 0 || limit > maxClaimBatch {
		return nil, ErrInvalidDelivery
	}

	var claims []Claim
	// The limit is a literal: a cached generic plan, blind to it and to the endpoint, read every due delivery.
	if err := s.db.WithContext(ctx).Raw(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now),
		due AS (
			SELECT delivery.id
			  FROM webhook_deliveries AS delivery
			  JOIN webhook_endpoints AS endpoint
			    ON endpoint.id = delivery.webhook_endpoint_id
			   AND endpoint.status = 'active'
			 WHERE delivery.webhook_endpoint_id = ?
			   AND delivery.status = 'pending'
			   AND delivery.next_attempt_at <= (SELECT now FROM db_time)
			   AND delivery.attempt_count < delivery.max_attempts
			 ORDER BY delivery.next_attempt_at, delivery.created_at, delivery.id
			 LIMIT `+strconv.Itoa(limit)+`
			 FOR UPDATE OF delivery SKIP LOCKED
		), judged AS MATERIALIZED (
			-- A detection its payment's confirmation or revert came after ends here, unsent and spending no attempt,
			-- when the endpoint receives that outcome: one that chose not to has the detection as its news.
			SELECT due.id, event.event_type = ? AND EXISTS (
			           SELECT 1 FROM outbox_events AS outcome
			            WHERE outcome.aggregate_type = event.aggregate_type AND outcome.aggregate_id = event.aggregate_id
			              AND outcome.occurred_at > event.occurred_at
			              AND outcome.event_type IN ('transaction.confirmed', 'transaction.reverted')
			              AND (endpoint.events IS NULL OR outcome.event_type = ANY (endpoint.events))) AS superseded
			  FROM due
			  JOIN webhook_deliveries AS delivery ON delivery.id = due.id
			  JOIN outbox_events AS event ON event.id = delivery.outbox_event_id
			  JOIN webhook_endpoints AS endpoint ON endpoint.id = delivery.webhook_endpoint_id
		), dropped AS (
			UPDATE webhook_deliveries AS delivery
			   SET status = 'superseded', next_attempt_at = NULL, terminal_at = db_time.now, updated_at = db_time.now
			  FROM judged, db_time
			 WHERE delivery.id = judged.id AND judged.superseded AND delivery.status = 'pending'
			RETURNING delivery.id, delivery.webhook_endpoint_id, delivery.outbox_event_id,
			          delivery.lease_fencing_token, delivery.attempt_count, delivery.max_attempts, true AS superseded
		), claimed AS (
			UPDATE webhook_deliveries AS delivery
			   SET status = 'delivering',
			       attempt_count = delivery.attempt_count + 1,
			       lease_fencing_token = delivery.lease_fencing_token + 1,
			       lease_owner = ?, lease_acquired_at = db_time.now,
			       lease_expires_at = db_time.now + (? * INTERVAL '1 microsecond'),
			       last_attempt_at = db_time.now, next_attempt_at = NULL,
			       updated_at = db_time.now
			  FROM judged, db_time
			 WHERE delivery.id = judged.id AND NOT judged.superseded AND delivery.status = 'pending'
			RETURNING delivery.id, delivery.webhook_endpoint_id, delivery.outbox_event_id,
			          delivery.lease_fencing_token, delivery.attempt_count, delivery.max_attempts, false AS superseded
		), taken AS (
			SELECT * FROM claimed UNION ALL SELECT * FROM dropped
		)
		SELECT taken.id AS delivery_id, taken.webhook_endpoint_id AS endpoint_id,
		       endpoint.url, endpoint.secret_version,
		       taken.lease_fencing_token AS fencing_token,
		       taken.attempt_count, taken.max_attempts,
		       event.id AS event_id, event.event_type, event.aggregate_type,
		       event.aggregate_id, event.schema_version, event.occurred_at,
		       CASE WHEN NOT taken.superseded THEN event.payload::text END AS payload, taken.superseded,
		       NOT taken.superseded AND event.event_type IN ('transaction.confirmed', 'transaction.reverted')
		           AND EXISTS (`+detectionInFlight+`) AS held
		  FROM taken
		  JOIN webhook_endpoints AS endpoint
		    ON endpoint.id = taken.webhook_endpoint_id
		  JOIN outbox_events AS event
		    ON event.id = taken.outbox_event_id
	`, endpointID, DetectedEvent, owner, leaseDuration.Microseconds(), DetectedEvent).Scan(&claims).Error; err != nil {
		return nil, fmt.Errorf("claim due webhook deliveries: %w", err)
	}
	return claims, nil
}

// The payment's detection older than the outcome, being sent to the endpoint; event names the outcome and
// taken.webhook_endpoint_id its endpoint. A later generation's detection holds no earlier outcome. A claim's own
// statement sees the rows it claims as they were, pending.
const detectionInFlight = `
	SELECT 1 FROM outbox_events AS detection
	  JOIN webhook_deliveries AS flight ON flight.outbox_event_id = detection.id
	 WHERE detection.aggregate_type = event.aggregate_type AND detection.aggregate_id = event.aggregate_id
	   AND detection.event_type = ? AND detection.occurred_at < event.occurred_at
	   AND flight.webhook_endpoint_id = taken.webhook_endpoint_id AND flight.status = 'delivering'`

// Whether the claimed outcome's payment still has an older detection in flight to the same endpoint.
func (s *Store) DetectionInFlight(ctx context.Context, claim Claim) (bool, error) {
	if s == nil || s.db == nil || ctx == nil {
		return false, ErrInvalidDelivery
	}
	var flying bool
	if err := s.db.WithContext(ctx).Raw(`
		SELECT EXISTS (`+detectionInFlight+`)
		  FROM outbox_events AS event, (SELECT ?::uuid AS webhook_endpoint_id) AS taken
		 WHERE event.id = ?
	`, DetectedEvent, claim.EndpointID, claim.EventID).Scan(&flying).Error; err != nil {
		return false, fmt.Errorf("look for the payment's detection in flight: %w", err)
	}
	return flying, nil
}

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
