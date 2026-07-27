package models

import (
	"time"

	"github.com/google/uuid"
)

// Models for migration 29 (signed webhook delivery). No signing secret is
// stored: it is derived from the deployment signing key plus the endpoint
// identity and secret version at signing time.

type WebhookEndpointStatus string

const (
	WebhookEndpointStatusActive   WebhookEndpointStatus = "active"
	WebhookEndpointStatusDisabled WebhookEndpointStatus = "disabled"
)

func (s WebhookEndpointStatus) Valid() bool {
	return s == WebhookEndpointStatusActive || s == WebhookEndpointStatusDisabled
}

// WebhookEndpoint is one project-owned HTTPS destination.
type WebhookEndpoint struct {
	ID                 uuid.UUID             `gorm:"type:uuid;primaryKey"`
	ProjectID          uuid.UUID             `gorm:"type:uuid;not null"`
	URL                string                `gorm:"column:url;not null"`
	Description        *string               ``
	SecretVersion      int                   `gorm:"not null;default:1"`
	Status             WebhookEndpointStatus `gorm:"type:varchar(16);not null;default:active"`
	DisabledReasonCode *string               ``
	CreatedBy          string                `gorm:"not null"`
	CreatedAt          time.Time             ``
	UpdatedAt          time.Time             ``
}

func (WebhookEndpoint) TableName() string { return "webhook_endpoints" }
