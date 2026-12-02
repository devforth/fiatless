package repositories

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/models"
	"fiatless/internal/webhooks"
)

// Never carries the response body or signing material: this record is shown to the merchant.
type WebhookDeliveryRecord struct {
	ID                     uuid.UUID  `gorm:"column:id"`
	EndpointID             uuid.UUID  `gorm:"column:endpoint_id"`
	EventID                uuid.UUID  `gorm:"column:event_id"`
	EventType              string     `gorm:"column:event_type"`
	Status                 string     `gorm:"column:status"`
	AttemptCount           int        `gorm:"column:attempt_count"`
	LastStatusCode         *int       `gorm:"column:last_status_code"`
	LastErrorCode          *string    `gorm:"column:last_error_code"`
	LastAttemptAt          *time.Time `gorm:"column:last_attempt_at"`
	NextAttemptAt          *time.Time `gorm:"column:next_attempt_at"`
	CompletedAt            *time.Time `gorm:"column:completed_at"`
	ReplayedFromDeliveryID *uuid.UUID `gorm:"column:replayed_from_delivery_id"`
	OccurredAt             time.Time  `gorm:"column:occurred_at"`
	CreatedAt              time.Time  `gorm:"column:created_at"`
	UpdatedAt              time.Time  `gorm:"column:updated_at"`
}

// One delivery and the exact body it sends and signs.
type WebhookDeliveryDetail struct {
	WebhookDeliveryRecord
	Body []byte
}

type WebhookDeliveryListQuery struct {
	Cursor     *PageCursor
	Limit      int
	EndpointID *uuid.UUID
	EventID    *uuid.UUID
	EventType  string
	Status     string
}

const webhookDeliveryColumns = `delivery.id,
	delivery.webhook_endpoint_id AS endpoint_id,
	delivery.outbox_event_id AS event_id,
	event.event_type,
	event.occurred_at,
	delivery.status,
	delivery.attempt_count,
	delivery.last_status_code,
	delivery.last_error_code,
	delivery.last_attempt_at,
	delivery.next_attempt_at,
	delivery.terminal_at AS completed_at,
	delivery.replayed_from_delivery_id,
	delivery.created_at,
	delivery.updated_at`

func validWebhookDeliveryStatus(value string) bool {
	switch value {
	case "pending", "delivering", "delivered", "failed", "superseded":
		return true
	default:
		return false
	}
}

// A type an endpoint can choose, or the test event.
func deliveredWebhookEventType(value string) bool {
	return value == webhooks.TestEvent || slices.Contains(webhooks.EventTypes, value)
}

func (s *SQLExternalAPIStore) ListWebhookDeliveries(
	ctx context.Context,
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
	if query.EventType != "" && !deliveredWebhookEventType(query.EventType) {
		return nil, &FieldError{Field: "event_type", Message: "event_type names no event type an endpoint receives",
			Err: ErrExternalAPIInvalid}
	}
	if err := refuseUnknownFilters(ctx, s.db,
		idFilter{"endpoint_id", "webhook_endpoints", "webhook endpoint", query.EndpointID},
		idFilter{"event_id", "outbox_events", "event", query.EventID}); err != nil {
		return nil, err
	}
	statement := s.db.WithContext(ctx).
		Table("webhook_deliveries AS delivery").
		Select(webhookDeliveryColumns).
		Joins("JOIN outbox_events AS event ON event.id = delivery.outbox_event_id").
		Order("delivery.created_at DESC, delivery.id DESC").
		Limit(query.Limit)
	if query.EndpointID != nil {
		statement = statement.Where("delivery.webhook_endpoint_id = ?", *query.EndpointID)
	}
	if query.EventID != nil {
		statement = statement.Where("delivery.outbox_event_id = ?", *query.EventID)
	}
	if query.EventType != "" {
		statement = statement.Where("event.event_type = ?", query.EventType)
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

// The body is rebuilt from the event as the worker builds it for each attempt.
func (s *SQLExternalAPIStore) GetWebhookDelivery(ctx context.Context, deliveryID uuid.UUID) (WebhookDeliveryDetail, error) {
	if s == nil || s.db == nil {
		return WebhookDeliveryDetail{}, errors.New("external API store is not initialized")
	}
	var rows []struct {
		WebhookDeliveryRecord
		AggregateType string `gorm:"column:aggregate_type"`
		AggregateID   string `gorm:"column:aggregate_id"`
		SchemaVersion int    `gorm:"column:schema_version"`
		Payload       string `gorm:"column:payload"`
	}
	if err := s.db.WithContext(ctx).
		Table("webhook_deliveries AS delivery").
		Select(webhookDeliveryColumns+`, event.aggregate_type, event.aggregate_id, event.schema_version,
			event.payload::text AS payload`).
		Joins("JOIN outbox_events AS event ON event.id = delivery.outbox_event_id").
		Where("delivery.id = ?", deliveryID).
		Limit(1).Scan(&rows).Error; err != nil {
		return WebhookDeliveryDetail{}, fmt.Errorf("load webhook delivery: %w", err)
	}
	if len(rows) == 0 {
		return WebhookDeliveryDetail{}, fmt.Errorf("%w: webhook delivery", ErrExternalAPINotFound)
	}
	row := rows[0]
	body, err := webhooks.EnvelopeBody(webhooks.Claim{
		EventID: row.EventID, EventType: row.EventType, AggregateType: row.AggregateType,
		AggregateID: row.AggregateID, SchemaVersion: row.SchemaVersion, OccurredAt: row.OccurredAt,
		Payload: []byte(row.Payload),
	})
	if err != nil {
		return WebhookDeliveryDetail{}, fmt.Errorf("encode webhook delivery %s: %w", deliveryID, err)
	}
	return WebhookDeliveryDetail{WebhookDeliveryRecord: row.WebhookDeliveryRecord, Body: body}, nil
}

// One endpoint.test event to an active endpoint, through the delivery path every event takes; whatever it chose.
func (s *SQLExternalAPIStore) SendWebhookTestEvent(
	ctx context.Context,
	endpointID uuid.UUID,
	requestedBy string,
) (WebhookDeliveryRecord, error) {
	if s == nil || s.db == nil {
		return WebhookDeliveryRecord{}, errors.New("external API store is not initialized")
	}
	requestedBy = strings.TrimSpace(requestedBy)
	if endpointID == uuid.Nil || requestedBy == "" || len(requestedBy) > 255 {
		return WebhookDeliveryRecord{}, fmt.Errorf("%w: endpoint and requesting principal are required",
			ErrExternalAPIInvalid)
	}
	var record WebhookDeliveryRecord
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// FOR SHARE waits for a disable in flight, so the delivery never meets an endpoint just disabled.
		var status []string
		if err := tx.Raw(`SELECT status FROM webhook_endpoints WHERE id = ? FOR SHARE`, endpointID).
			Scan(&status).Error; err != nil {
			return fmt.Errorf("lock webhook endpoint: %w", err)
		}
		if len(status) == 0 {
			return fmt.Errorf("%w: webhook endpoint", ErrExternalAPINotFound)
		}
		if status[0] != string(models.WebhookEndpointStatusActive) {
			return errWebhookEndpointDisabled
		}
		// Written published: no fan-out reads it, whatever Delivered says of its aggregate.
		eventID, deliveryID := uuid.New(), uuid.New()
		if err := tx.Exec(`
			INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id, schema_version,
			                           payload, occurred_at, available_at, created_at, published_at)
			SELECT ?, 'webhook-endpoint-test:' || ?::text, ?, ?, ?::text, 1,
			       jsonb_build_object('endpoint_id', ?::text), db_time.now, db_time.now, db_time.now, db_time.now
			  FROM (SELECT clock_timestamp() AS now) AS db_time
		`, eventID, eventID, webhooks.TestEvent, webhooks.TestEventAggregate, endpointID, endpointID).Error; err != nil {
			return fmt.Errorf("write the webhook test event: %w", err)
		}
		if err := tx.Exec(`
			INSERT INTO webhook_deliveries (
				id, outbox_event_id, webhook_endpoint_id, status, attempt_count, next_attempt_at,
				replay_generation, created_at, updated_at
			)
			SELECT ?, ?, ?, 'pending', 0, db_time.now, 0, db_time.now, db_time.now
			  FROM (SELECT clock_timestamp() AS now) AS db_time
		`, deliveryID, eventID, endpointID).Error; err != nil {
			return fmt.Errorf("queue the webhook test event: %w", err)
		}
		if err := auditWebhookEndpoint(tx, requestedBy, "webhook_endpoint.test", endpointID, nil,
			map[string]any{"event_id": eventID, "delivery_id": deliveryID}); err != nil {
			return err
		}
		return loadWebhookDelivery(tx, "delivery.id = ?", &record, deliveryID)
	})
	if err != nil {
		return WebhookDeliveryRecord{}, err
	}
	return record, nil
}

func loadWebhookDelivery(tx *gorm.DB, where any, record *WebhookDeliveryRecord, args ...any) error {
	loaded := tx.Table("webhook_deliveries AS delivery").
		Select(webhookDeliveryColumns).
		Joins("JOIN outbox_events AS event ON event.id = delivery.outbox_event_id").
		Where(where, args...).
		Limit(1).
		Scan(record)
	if loaded.Error != nil {
		return fmt.Errorf("load webhook delivery: %w", loaded.Error)
	}
	if loaded.RowsAffected == 0 {
		return fmt.Errorf("%w: webhook delivery", ErrExternalAPINotFound)
	}
	return nil
}

// Idempotent: a replay is keyed by (event, endpoint, generation + 1), so a retry gets the first row; created says
// whether this call made it.
func (s *SQLExternalAPIStore) ReplayWebhookDelivery(
	ctx context.Context,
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
			 WHERE delivery.id = ?
			 FOR UPDATE OF delivery
		`, deliveryID).Scan(&source)
		if loaded.Error != nil {
			return fmt.Errorf("load webhook delivery to replay: %w", loaded.Error)
		}
		if loaded.RowsAffected == 0 {
			return fmt.Errorf("%w: webhook delivery", ErrExternalAPINotFound)
		}
		// Owner 11-30: a delivered one may be sent again too; one still in flight, or superseded, may not.
		if source.Status != "failed" && source.Status != "delivered" {
			return &ConflictError{Code: "webhook_delivery_not_failed", Message: fmt.Sprintf(
				"only a failed or delivered delivery can be replayed; this one is %s", source.Status)}
		}
		if source.EndpointStatus != "active" {
			return errWebhookEndpointDisabled
		}

		inserted := tx.Exec(`
			INSERT INTO webhook_deliveries (
				id, outbox_event_id, webhook_endpoint_id,
				status, attempt_count, max_attempts, next_attempt_at,
				replay_generation, replayed_from_delivery_id, replay_requested_by,
				created_at, updated_at
			)
			SELECT gen_random_uuid(), ?, ?, 'pending', 0, ?, db_time.now,
			       ?, ?, ?, db_time.now, db_time.now
			  FROM (SELECT clock_timestamp() AS now) AS db_time
			ON CONFLICT (outbox_event_id, webhook_endpoint_id, replay_generation)
			DO NOTHING
		`,
			source.EventID, source.EndpointID, source.MaxAttempts,
			source.ReplayGeneration+1, source.ID, requestedBy,
		)
		if inserted.Error != nil {
			return fmt.Errorf("replay webhook delivery: %w", inserted.Error)
		}
		created = inserted.RowsAffected == 1
		if err := loadWebhookDelivery(tx, `delivery.outbox_event_id = ? AND delivery.webhook_endpoint_id = ?
			AND delivery.replay_generation = ?`, &record, source.EventID, source.EndpointID, source.ReplayGeneration+1); err != nil {
			return err
		}
		// Each replay names its key; a call answered with an earlier replay sends nothing, so it records nothing.
		if !created {
			return nil
		}
		return RecordOperatorAudit(tx, "operator:"+requestedBy, "webhook_delivery.replay", "webhook_delivery",
			record.ID.String(), nil, map[string]any{"replayed_from_delivery_id": source.ID.String(),
				"event_id": source.EventID.String(), "endpoint_id": source.EndpointID.String()})
	})
	if err != nil {
		return WebhookDeliveryRecord{}, false, err
	}
	return record, created, nil
}
