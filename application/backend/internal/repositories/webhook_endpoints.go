package repositories

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// Not idempotency-keyed: a stored response would put the signing secret at rest; the url is unique.

// Error wording only: the quota trigger owns the count under a lock; counting here would race.
const maxWebhookEndpoints = 20

const pgProgramLimitExceeded = "54000"

// Bounded vocabulary, never free text: the code is stored and shown back.
var webhookReasonCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,99}$`)

// Never carries the signing secret; callers derive it from the deployment key and Version.
type WebhookEndpointRecord struct {
	ID                 uuid.UUID `gorm:"column:id"`
	URL                string    `gorm:"column:url"`
	Description        *string   `gorm:"column:description"`
	SecretVersion      int       `gorm:"column:secret_version"`
	Status             string    `gorm:"column:status"`
	DisabledReasonCode *string   `gorm:"column:disabled_reason_code"`
	// Whether the endpoint receives transaction.detected.
	TransactionDetected bool      `gorm:"column:transaction_detected"`
	CreatedAt           time.Time `gorm:"column:created_at"`
	UpdatedAt           time.Time `gorm:"column:updated_at"`
}

type RegisterWebhookEndpointParams struct {
	URL          string
	Description  string
	RegisteredBy string
	// Nil keeps a registered endpoint's choice, and gives a new one transaction.detected.
	TransactionDetected *bool
}

type WebhookEndpointListQuery struct {
	Cursor *PageCursor
	Limit  int
}

// Re-registering a URL returns the stored row; only its creation and a rotation hand out a secret.
func (s *SQLExternalAPIStore) RegisterWebhookEndpoint(
	ctx context.Context,
	params RegisterWebhookEndpointParams,
) (WebhookEndpointRecord, bool, error) {
	if s == nil || s.db == nil {
		return WebhookEndpointRecord{}, false, errors.New("external API store is not initialized")
	}
	endpointURL, err := normalizeWebhookURL(params.URL)
	if err != nil {
		return WebhookEndpointRecord{}, false, err
	}
	description := strings.TrimSpace(params.Description)
	if utf8.RuneCountInString(description) > 255 {
		return WebhookEndpointRecord{}, false, fmt.Errorf(
			"%w: description must be at most 255 characters", ErrExternalAPIInvalid)
	}
	registeredBy := strings.TrimSpace(params.RegisteredBy)
	if registeredBy == "" || len(registeredBy) > 128 {
		return WebhookEndpointRecord{}, false, fmt.Errorf(
			"%w: registering principal is required", ErrExternalAPIInvalid)
	}

	var (
		record  WebhookEndpointRecord
		created bool
	)
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		existing, err := loadWebhookEndpointByURL(tx, endpointURL)
		if err != nil {
			return err
		}
		if existing != nil {
			record = *existing
			if params.TransactionDetected == nil || *params.TransactionDetected == existing.TransactionDetected {
				return nil
			}
			// The same URL again sets the choice it sends.
			if err := tx.Exec(`
				UPDATE webhook_endpoints SET transaction_detected = ?, updated_at = clock_timestamp() WHERE id = ?
			`, *params.TransactionDetected, existing.ID).Error; err != nil {
				return fmt.Errorf("set the webhook endpoint's transaction.detected choice: %w", err)
			}
			if err := auditWebhookEndpoint(tx, registeredBy, "webhook_endpoint.set_transaction_detected", existing.ID,
				map[string]any{"transaction_detected": existing.TransactionDetected},
				map[string]any{"transaction_detected": *params.TransactionDetected}); err != nil {
				return err
			}
			stored, err := loadWebhookEndpoint(tx, existing.ID)
			if err != nil {
				return err
			}
			record = *stored
			return nil
		}

		var descriptionValue *string
		if description != "" {
			descriptionValue = &description
		}
		detected := params.TransactionDetected == nil || *params.TransactionDetected
		endpointID := uuid.New()
		if err := tx.Exec(`
			INSERT INTO webhook_endpoints (
				id, url, description, secret_version, status,
				transaction_detected, created_by, created_at, updated_at
			) VALUES (?, ?, ?, 1, 'active', ?, ?, now(), now())
		`, endpointID, endpointURL, descriptionValue, detected, registeredBy).Error; err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == pgProgramLimitExceeded {
				return fmt.Errorf("%w: a project may register at most %d active webhook endpoints: %s",
					ErrExternalAPIConflict, maxWebhookEndpoints, pgErr.Message)
			}
			return fmt.Errorf("register webhook endpoint: %w", err)
		}
		if err := auditWebhookEndpoint(tx, registeredBy, "webhook_endpoint.register", endpointID, nil,
			map[string]any{"status": "active", "secret_version": 1, "transaction_detected": detected}); err != nil {
			return err
		}
		stored, err := loadWebhookEndpoint(tx, endpointID)
		if err != nil {
			return err
		}
		record, created = *stored, true
		return nil
	})
	if err != nil {
		return WebhookEndpointRecord{}, false, err
	}
	return record, created, nil
}

func (s *SQLExternalAPIStore) ListWebhookEndpoints(
	ctx context.Context,
	query WebhookEndpointListQuery,
) ([]WebhookEndpointRecord, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("external API store is not initialized")
	}
	if err := validatePageQuery(query.Cursor, query.Limit); err != nil {
		return nil, err
	}
	statement := s.db.WithContext(ctx).
		Table("webhook_endpoints").
		Select(webhookEndpointColumns).
		Order("created_at DESC, id DESC").
		Limit(query.Limit)
	if query.Cursor != nil {
		statement = statement.Where(
			"(created_at, id) < (?, ?)", query.Cursor.CreatedAt, query.Cursor.ID)
	}
	records := make([]WebhookEndpointRecord, 0, query.Limit)
	if err := statement.Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("list webhook endpoints: %w", err)
	}
	return records, nil
}

// Endpoints are never deleted, so the record of what was sent to them survives.
func (s *SQLExternalAPIStore) DisableWebhookEndpoint(
	ctx context.Context,
	endpointID uuid.UUID,
	reasonCode string,
	keyID string,
) (WebhookEndpointRecord, error) {
	reasonCode = strings.TrimSpace(reasonCode)
	if reasonCode == "" {
		reasonCode = "disabled_by_operator"
	}
	if !webhookReasonCodePattern.MatchString(reasonCode) {
		return WebhookEndpointRecord{}, fmt.Errorf(
			"%w: reason code must be lowercase snake_case", ErrExternalAPIInvalid)
	}
	return s.updateWebhookEndpoint(ctx, endpointID, keyID, func(tx *gorm.DB, current WebhookEndpointRecord) error {
		if current.Status == string(models.WebhookEndpointStatusDisabled) {
			return nil
		}
		if err := tx.Exec(`
			UPDATE webhook_endpoints
			   SET status = 'disabled', disabled_reason_code = ?,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'active'
		`, reasonCode, endpointID).Error; err != nil {
			return err
		}
		return auditWebhookEndpoint(tx, keyID, "webhook_endpoint.disable", endpointID,
			map[string]any{"status": current.Status},
			map[string]any{"status": "disabled", "disabled_reason_code": reasonCode})
	})
}

func (s *SQLExternalAPIStore) RotateWebhookEndpointSecret(
	ctx context.Context,
	endpointID uuid.UUID,
	keyID string,
) (WebhookEndpointRecord, error) {
	return s.updateWebhookEndpoint(ctx, endpointID, keyID, func(tx *gorm.DB, current WebhookEndpointRecord) error {
		if current.Status != string(models.WebhookEndpointStatusActive) {
			return fmt.Errorf("%w: only an active endpoint can rotate its secret",
				ErrExternalAPIConflict)
		}
		if err := tx.Exec(`
			UPDATE webhook_endpoints
			   SET secret_version = secret_version + 1, updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'active'
		`, endpointID).Error; err != nil {
			return err
		}
		return auditWebhookEndpoint(tx, keyID, "webhook_endpoint.rotate_secret", endpointID,
			map[string]any{"secret_version": current.SecretVersion},
			map[string]any{"secret_version": current.SecretVersion + 1})
	})
}

func (s *SQLExternalAPIStore) updateWebhookEndpoint(
	ctx context.Context,
	endpointID uuid.UUID,
	keyID string,
	mutate func(*gorm.DB, WebhookEndpointRecord) error,
) (WebhookEndpointRecord, error) {
	if s == nil || s.db == nil {
		return WebhookEndpointRecord{}, errors.New("external API store is not initialized")
	}
	if endpointID == uuid.Nil {
		return WebhookEndpointRecord{}, fmt.Errorf(
			"%w: endpoint id is required", ErrExternalAPIInvalid)
	}
	if keyID == "" || len(keyID) > 128 {
		return WebhookEndpointRecord{}, fmt.Errorf(
			"%w: the calling key is required", ErrExternalAPIInvalid)
	}
	var record WebhookEndpointRecord
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var locked int64
		if err := tx.Raw(`
			SELECT 1 FROM webhook_endpoints
			 WHERE id = ? FOR UPDATE
		`, endpointID).Scan(&locked).Error; err != nil {
			return fmt.Errorf("lock webhook endpoint: %w", err)
		}
		current, err := loadWebhookEndpoint(tx, endpointID)
		if err != nil {
			return err
		}
		if err := mutate(tx, *current); err != nil {
			return err
		}
		updated, err := loadWebhookEndpoint(tx, endpointID)
		if err != nil {
			return err
		}
		record = *updated
		return nil
	})
	if err != nil {
		return WebhookEndpointRecord{}, err
	}
	return record, nil
}

// Named as the API's other doors name a key, so a leaked key's changes to endpoints are found by it.
func auditWebhookEndpoint(
	tx *gorm.DB, keyID, action string, endpointID uuid.UUID, before, after map[string]any,
) error {
	var states [2]any
	for index, state := range [2]map[string]any{before, after} {
		if state == nil {
			continue
		}
		encoded, err := json.Marshal(state)
		if err != nil {
			return fmt.Errorf("encode the audit row of %s: %w", action, err)
		}
		states[index] = string(encoded)
	}
	if err := tx.Exec(`
		INSERT INTO audit_events (
			id, actor_type, actor_id, action, target_type, target_id, before_state, after_state, occurred_at
		) VALUES (?, ?, ?, ?, 'webhook_endpoint', ?, ?::jsonb, ?::jsonb, clock_timestamp())
	`, uuid.New(), models.AuditActorTypeAdminUser, "operator:"+keyID, action, endpointID.String(),
		states[0], states[1]).Error; err != nil {
		return fmt.Errorf("record the audit row of %s: %w", action, err)
	}
	return nil
}

const webhookEndpointColumns = `id, url, description, secret_version,
	status, disabled_reason_code, transaction_detected, created_at, updated_at`

func loadWebhookEndpoint(tx *gorm.DB, endpointID uuid.UUID) (*WebhookEndpointRecord, error) {
	var records []WebhookEndpointRecord
	if err := tx.Table("webhook_endpoints").
		Select(webhookEndpointColumns).
		Where("id = ?", endpointID).
		Limit(1).Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("load webhook endpoint: %w", err)
	}
	if len(records) == 0 {
		return nil, fmt.Errorf("%w: webhook endpoint", ErrExternalAPINotFound)
	}
	return &records[0], nil
}

func loadWebhookEndpointByURL(tx *gorm.DB, endpointURL string) (*WebhookEndpointRecord, error) {
	var records []WebhookEndpointRecord
	if err := tx.Table("webhook_endpoints").
		Select(webhookEndpointColumns).
		Where("url = ?", endpointURL).
		Limit(1).Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("load webhook endpoint by url: %w", err)
	}
	if len(records) == 0 {
		return nil, nil
	}
	return &records[0], nil
}

func normalizeWebhookURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 {
		return "", fmt.Errorf("%w: url is required and must be at most 2048 characters",
			ErrExternalAPIInvalid)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("%w: url is not parseable", ErrExternalAPIInvalid)
	}
	if parsed.Scheme != "https" {
		return "", fmt.Errorf("%w: url must use https", ErrExternalAPIInvalid)
	}
	if parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		return "", fmt.Errorf("%w: url must have a host and carry no credentials or fragment",
			ErrExternalAPIInvalid)
	}
	return parsed.String(), nil
}
