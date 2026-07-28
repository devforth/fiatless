package repositories

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// Endpoint management is deliberately not idempotency-keyed. The registration
// response carries the derived signing secret, and a stored idempotency
// response would put that secret at rest — defeating the derive-never-store
// design. (project_id, url) is unique instead, so re-registering the same
// destination returns the same endpoint rather than creating a second one.

// maxWebhookEndpointsPerProject is only the wording of the error this package
// returns. Migration 77 owns the quota: it takes a per-project transaction
// advisory lock and counts inside the INSERT, so two concurrent registrations
// at the limit can no longer both pass. Counting here first would be a
// duplicate of that check and would still be raceable, so this package does
// not count at all.
const maxWebhookEndpointsPerProject = 20

// pgProgramLimitExceeded is the SQLSTATE migration 77's quota trigger raises.
const pgProgramLimitExceeded = "54000"

// The stored reason code is a bounded operator vocabulary, never free text: it
// is persisted and shown back, so it must not become a body-carrying field.
var webhookReasonCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,99}$`)

// WebhookEndpointRecord is the external projection of one registered
// destination. It never carries the signing secret; the secret is derived by
// the caller from the deployment key and this record's version.
type WebhookEndpointRecord struct {
	ID                 uuid.UUID `gorm:"column:id"`
	ProjectID          uuid.UUID `gorm:"column:project_id"`
	URL                string    `gorm:"column:url"`
	Description        *string   `gorm:"column:description"`
	SecretVersion      int       `gorm:"column:secret_version"`
	Status             string    `gorm:"column:status"`
	DisabledReasonCode *string   `gorm:"column:disabled_reason_code"`
	CreatedAt          time.Time `gorm:"column:created_at"`
	UpdatedAt          time.Time `gorm:"column:updated_at"`
}

type RegisterWebhookEndpointParams struct {
	URL          string
	Description  string
	RegisteredBy string
}

type WebhookEndpointListQuery struct {
	Cursor *PageCursor
	Limit  int
}

// RegisterWebhookEndpoint returns the endpoint and whether this call created
// it. Re-registering an existing URL returns the stored row unchanged, so an
// integrator that retries a timed-out registration recovers its secret instead
// of accumulating duplicate destinations.
func (s *SQLExternalAPIStore) RegisterWebhookEndpoint(
	ctx context.Context,
	projectID uuid.UUID,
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
	if len(description) > 255 {
		return WebhookEndpointRecord{}, false, fmt.Errorf(
			"%w: description must be at most 255 characters", ErrExternalAPIInvalid)
	}
	registeredBy := strings.TrimSpace(params.RegisteredBy)
	if registeredBy == "" || len(registeredBy) > 255 {
		return WebhookEndpointRecord{}, false, fmt.Errorf(
			"%w: registering principal is required", ErrExternalAPIInvalid)
	}

	var (
		record  WebhookEndpointRecord
		created bool
	)
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.ensureActiveProject(ctx, tx, projectID); err != nil {
			return err
		}
		existing, err := loadWebhookEndpointByURL(tx, projectID, endpointURL)
		if err != nil {
			return err
		}
		if existing != nil {
			record = *existing
			return nil
		}

		var descriptionValue *string
		if description != "" {
			descriptionValue = &description
		}
		endpointID := uuid.New()
		if err := tx.Exec(`
			INSERT INTO webhook_endpoints (
				id, project_id, url, description, secret_version, status,
				created_by, created_at, updated_at
			) VALUES (?, ?, ?, ?, 1, 'active', ?, now(), now())
		`, endpointID, projectID, endpointURL, descriptionValue, registeredBy).Error; err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == pgProgramLimitExceeded {
				return fmt.Errorf("%w: a project may register at most %d active webhook endpoints: %s",
					ErrExternalAPIConflict, maxWebhookEndpointsPerProject, pgErr.Message)
			}
			return fmt.Errorf("register webhook endpoint: %w", err)
		}
		stored, err := loadWebhookEndpoint(tx, projectID, endpointID)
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
	projectID uuid.UUID,
	query WebhookEndpointListQuery,
) ([]WebhookEndpointRecord, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("external API store is not initialized")
	}
	if err := validatePageQuery(query.Cursor, query.Limit); err != nil {
		return nil, err
	}
	if err := s.ensureActiveProject(ctx, s.db, projectID); err != nil {
		return nil, err
	}
	statement := s.db.WithContext(ctx).
		Table("webhook_endpoints").
		Select(webhookEndpointColumns).
		Where("project_id = ?", projectID).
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

// DisableWebhookEndpoint stops future fan-out. Deliveries already queued keep
// their evidence: an endpoint is never deleted, so the record of what was sent
// to it survives.
func (s *SQLExternalAPIStore) DisableWebhookEndpoint(
	ctx context.Context,
	projectID uuid.UUID,
	endpointID uuid.UUID,
	reasonCode string,
) (WebhookEndpointRecord, error) {
	reasonCode = strings.TrimSpace(reasonCode)
	if reasonCode == "" {
		reasonCode = "disabled_by_operator"
	}
	if !webhookReasonCodePattern.MatchString(reasonCode) {
		return WebhookEndpointRecord{}, fmt.Errorf(
			"%w: reason code must be lowercase snake_case", ErrExternalAPIInvalid)
	}
	return s.updateWebhookEndpoint(ctx, projectID, endpointID, func(tx *gorm.DB, current WebhookEndpointRecord) error {
		if current.Status == string(models.WebhookEndpointStatusDisabled) {
			return nil
		}
		return tx.Exec(`
			UPDATE webhook_endpoints
			   SET status = 'disabled', disabled_reason_code = ?,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND project_id = ? AND status = 'active'
		`, reasonCode, endpointID, projectID).Error
	})
}

// RotateWebhookEndpointSecret bumps the version. The previous secret stops
// being produced immediately, so an integrator rotates by reading the new
// secret from this response.
func (s *SQLExternalAPIStore) RotateWebhookEndpointSecret(
	ctx context.Context,
	projectID uuid.UUID,
	endpointID uuid.UUID,
) (WebhookEndpointRecord, error) {
	return s.updateWebhookEndpoint(ctx, projectID, endpointID, func(tx *gorm.DB, current WebhookEndpointRecord) error {
		if current.Status != string(models.WebhookEndpointStatusActive) {
			return fmt.Errorf("%w: only an active endpoint can rotate its secret",
				ErrExternalAPIConflict)
		}
		return tx.Exec(`
			UPDATE webhook_endpoints
			   SET secret_version = secret_version + 1, updated_at = clock_timestamp()
			 WHERE id = ? AND project_id = ? AND status = 'active'
		`, endpointID, projectID).Error
	})
}

func (s *SQLExternalAPIStore) updateWebhookEndpoint(
	ctx context.Context,
	projectID uuid.UUID,
	endpointID uuid.UUID,
	mutate func(*gorm.DB, WebhookEndpointRecord) error,
) (WebhookEndpointRecord, error) {
	if s == nil || s.db == nil {
		return WebhookEndpointRecord{}, errors.New("external API store is not initialized")
	}
	if endpointID == uuid.Nil {
		return WebhookEndpointRecord{}, fmt.Errorf(
			"%w: endpoint id is required", ErrExternalAPIInvalid)
	}
	var record WebhookEndpointRecord
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.ensureActiveProject(ctx, tx, projectID); err != nil {
			return err
		}
		var locked int64
		if err := tx.Raw(`
			SELECT 1 FROM webhook_endpoints
			 WHERE id = ? AND project_id = ? FOR UPDATE
		`, endpointID, projectID).Scan(&locked).Error; err != nil {
			return fmt.Errorf("lock webhook endpoint: %w", err)
		}
		current, err := loadWebhookEndpoint(tx, projectID, endpointID)
		if err != nil {
			return err
		}
		if err := mutate(tx, *current); err != nil {
			return err
		}
		updated, err := loadWebhookEndpoint(tx, projectID, endpointID)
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

const webhookEndpointColumns = `id, project_id, url, description, secret_version,
	status, disabled_reason_code, created_at, updated_at`

func loadWebhookEndpoint(tx *gorm.DB, projectID, endpointID uuid.UUID) (*WebhookEndpointRecord, error) {
	var records []WebhookEndpointRecord
	if err := tx.Table("webhook_endpoints").
		Select(webhookEndpointColumns).
		Where("id = ? AND project_id = ?", endpointID, projectID).
		Limit(1).Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("load webhook endpoint: %w", err)
	}
	if len(records) == 0 {
		return nil, fmt.Errorf("%w: webhook endpoint", ErrExternalAPINotFound)
	}
	return &records[0], nil
}

func loadWebhookEndpointByURL(tx *gorm.DB, projectID uuid.UUID, endpointURL string) (*WebhookEndpointRecord, error) {
	var records []WebhookEndpointRecord
	if err := tx.Table("webhook_endpoints").
		Select(webhookEndpointColumns).
		Where("project_id = ? AND url = ?", projectID, endpointURL).
		Limit(1).Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("load webhook endpoint by url: %w", err)
	}
	if len(records) == 0 {
		return nil, nil
	}
	return &records[0], nil
}

// normalizeWebhookURL enforces the transport the signature scheme assumes.
// Delivery itself is additionally guarded by an SSRF-restricted transport; this
// check exists so an unusable endpoint is refused at registration rather than
// failing silently for every future event.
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
