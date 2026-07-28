package repositories

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// WebhookDeliveryRecord is the merchant-visible evidence of one attempt series
// for one event at one endpoint. It deliberately carries no response body and
// no signing material: the endpoint's reply is reduced to a status code and a
// bounded safe code before it is ever stored (migration 29).
type WebhookDeliveryRecord struct {
	ID                     uuid.UUID  `gorm:"column:id"`
	EndpointID             uuid.UUID  `gorm:"column:endpoint_id"`
	EventID                uuid.UUID  `gorm:"column:event_id"`
	EventType              string     `gorm:"column:event_type"`
	Status                 string     `gorm:"column:status"`
	AttemptCount           int        `gorm:"column:attempt_count"`
	MaxAttempts            int        `gorm:"column:max_attempts"`
	LastStatusCode         *int       `gorm:"column:last_status_code"`
	LastErrorCode          *string    `gorm:"column:last_error_code"`
	LastAttemptAt          *time.Time `gorm:"column:last_attempt_at"`
	NextAttemptAt          *time.Time `gorm:"column:next_attempt_at"`
	DeliveredAt            *time.Time `gorm:"column:delivered_at"`
	TerminalAt             *time.Time `gorm:"column:terminal_at"`
	ReplayGeneration       int        `gorm:"column:replay_generation"`
	ReplayedFromDeliveryID *uuid.UUID `gorm:"column:replayed_from_delivery_id"`
	OccurredAt             time.Time  `gorm:"column:occurred_at"`
	CreatedAt              time.Time  `gorm:"column:created_at"`
	UpdatedAt              time.Time  `gorm:"column:updated_at"`
}

type WebhookDeliveryListQuery struct {
	Cursor     *PageCursor
	Limit      int
	EndpointID *uuid.UUID
	// Status filters the ledger; "failed" is the dead-letter queue.
	Status string
}

const webhookDeliveryColumns = `delivery.id,
	delivery.webhook_endpoint_id AS endpoint_id,
	delivery.outbox_event_id AS event_id,
	event.event_type,
	event.occurred_at,
	delivery.status,
	delivery.attempt_count,
	delivery.max_attempts,
	delivery.last_status_code,
	delivery.last_error_code,
	delivery.last_attempt_at,
	delivery.next_attempt_at,
	delivery.delivered_at,
	delivery.terminal_at,
	delivery.replay_generation,
	delivery.replayed_from_delivery_id,
	delivery.created_at,
	delivery.updated_at`

func validWebhookDeliveryStatus(value string) bool {
	switch value {
	case "pending", "delivering", "delivered", "failed":
		return true
	default:
		return false
	}
}

// ListWebhookDeliveries is the authenticated delivery and dead-letter view.
// Without it an integrator that missed an event has no way to tell "never
// dispatched" from "dispatched and the endpoint refused it twelve times".
func (s *SQLExternalAPIStore) ListWebhookDeliveries(
	ctx context.Context,
	projectID uuid.UUID,
	query WebhookDeliveryListQuery,
) ([]WebhookDeliveryRecord, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("external API store is not initialized")
	}
	if err := validatePageQuery(query.Cursor, query.Limit); err != nil {
		return nil, err
	}
	if query.Status != "" && !validWebhookDeliveryStatus(query.Status) {
		return nil, fmt.Errorf("%w: invalid delivery status", ErrExternalAPIInvalid)
	}
	if err := s.ensureActiveProject(ctx, s.db, projectID); err != nil {
		return nil, err
	}
	statement := s.db.WithContext(ctx).
		Table("webhook_deliveries AS delivery").
		Select(webhookDeliveryColumns).
		Joins("JOIN outbox_events AS event ON event.id = delivery.outbox_event_id").
		Where("delivery.project_id = ?", projectID).
		Order("delivery.created_at DESC, delivery.id DESC").
		Limit(query.Limit)
	if query.EndpointID != nil {
		statement = statement.Where("delivery.webhook_endpoint_id = ?", *query.EndpointID)
	}
	if query.Status != "" {
		statement = statement.Where("delivery.status = ?", query.Status)
	}
	if query.Cursor != nil {
		statement = statement.Where(
			"(delivery.created_at, delivery.id) < (?, ?)", query.Cursor.CreatedAt, query.Cursor.ID)
	}
	records := make([]WebhookDeliveryRecord, 0, query.Limit)
	if err := statement.Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("list webhook deliveries: %w", err)
	}
	return records, nil
}

// ReplayWebhookDelivery re-dispatches a dead-lettered delivery as a NEW row at
// the next replay generation, leaving the failure it came from untouched.
//
// It is idempotent by construction rather than by convention: the replay's
// identity is (event, endpoint, source generation + 1), so calling it twice
// resolves to the same row the first call created and the second call inserts
// nothing. The returned flag says whether this call was the one that created
// it, so a caller can tell a fresh replay from a repeat.
//
// A delivery that already succeeded is refused, and so is a chain whose replay
// already succeeded: replaying generation 0 after generation 1 was delivered
// conflicts with generation 1 and re-dispatches nothing.
func (s *SQLExternalAPIStore) ReplayWebhookDelivery(
	ctx context.Context,
	projectID uuid.UUID,
	deliveryID uuid.UUID,
	requestedBy string,
) (WebhookDeliveryRecord, bool, error) {
	if s == nil || s.db == nil {
		return WebhookDeliveryRecord{}, false, errors.New("external API store is not initialized")
	}
	if deliveryID == uuid.Nil {
		return WebhookDeliveryRecord{}, false, fmt.Errorf(
			"%w: delivery id is required", ErrExternalAPIInvalid)
	}
	requestedBy = strings.TrimSpace(requestedBy)
	if requestedBy == "" || len(requestedBy) > 255 {
		return WebhookDeliveryRecord{}, false, fmt.Errorf(
			"%w: requesting principal is required", ErrExternalAPIInvalid)
	}

	var (
		record  WebhookDeliveryRecord
		created bool
	)
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.ensureActiveProject(ctx, tx, projectID); err != nil {
			return err
		}
		var source struct {
			ID               uuid.UUID `gorm:"column:id"`
			EventID          uuid.UUID `gorm:"column:event_id"`
			EndpointID       uuid.UUID `gorm:"column:endpoint_id"`
			Status           string    `gorm:"column:status"`
			MaxAttempts      int       `gorm:"column:max_attempts"`
			ReplayGeneration int       `gorm:"column:replay_generation"`
			EndpointStatus   string    `gorm:"column:endpoint_status"`
		}
		loaded := tx.Raw(`
			SELECT delivery.id, delivery.outbox_event_id AS event_id,
			       delivery.webhook_endpoint_id AS endpoint_id, delivery.status,
			       delivery.max_attempts, delivery.replay_generation,
			       endpoint.status AS endpoint_status
			  FROM webhook_deliveries AS delivery
			  JOIN webhook_endpoints AS endpoint
			    ON endpoint.id = delivery.webhook_endpoint_id
			 WHERE delivery.id = ? AND delivery.project_id = ?
			 FOR UPDATE OF delivery
		`, deliveryID, projectID).Scan(&source)
		if loaded.Error != nil {
			return fmt.Errorf("load webhook delivery to replay: %w", loaded.Error)
		}
		if loaded.RowsAffected == 0 {
			return fmt.Errorf("%w: webhook delivery", ErrExternalAPINotFound)
		}
		switch source.Status {
		case "failed":
		case "delivered":
			return fmt.Errorf("%w: this delivery already succeeded and must not be sent again",
				ErrExternalAPIConflict)
		default:
			return fmt.Errorf("%w: only a dead-lettered delivery can be replayed, this one is %s",
				ErrExternalAPIConflict, source.Status)
		}
		if source.EndpointStatus != "active" {
			return fmt.Errorf("%w: the endpoint is disabled and cannot receive a replay",
				ErrExternalAPIConflict)
		}

		inserted := tx.Exec(`
			INSERT INTO webhook_deliveries (
				id, outbox_event_id, webhook_endpoint_id, project_id,
				status, attempt_count, max_attempts, next_attempt_at,
				replay_generation, replayed_from_delivery_id, replay_requested_by,
				created_at, updated_at
			)
			SELECT gen_random_uuid(), ?, ?, ?, 'pending', 0, ?, db_time.now,
			       ?, ?, ?, db_time.now, db_time.now
			  FROM (SELECT clock_timestamp() AS now) AS db_time
			ON CONFLICT (outbox_event_id, webhook_endpoint_id, replay_generation)
			DO NOTHING
		`,
			source.EventID, source.EndpointID, projectID, source.MaxAttempts,
			source.ReplayGeneration+1, source.ID, requestedBy,
		)
		if inserted.Error != nil {
			return fmt.Errorf("replay webhook delivery: %w", inserted.Error)
		}
		created = inserted.RowsAffected == 1

		replayed := tx.Table("webhook_deliveries AS delivery").
			Select(webhookDeliveryColumns).
			Joins("JOIN outbox_events AS event ON event.id = delivery.outbox_event_id").
			Where(`delivery.outbox_event_id = ? AND delivery.webhook_endpoint_id = ?
			       AND delivery.replay_generation = ?`,
				source.EventID, source.EndpointID, source.ReplayGeneration+1).
			Limit(1).
			Scan(&record)
		if replayed.Error != nil {
			return fmt.Errorf("load replayed webhook delivery: %w", replayed.Error)
		}
		if replayed.RowsAffected == 0 {
			return fmt.Errorf("%w: webhook delivery replay", ErrExternalAPINotFound)
		}
		return nil
	})
	if err != nil {
		return WebhookDeliveryRecord{}, false, err
	}
	return record, created, nil
}
