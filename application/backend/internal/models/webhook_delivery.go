package models

// Models for migration 29 (signed webhook delivery). No signing secret is
// stored: it is derived from the deployment signing key plus the endpoint
// identity and secret version at signing time.

type WebhookEndpointStatus string

const (
	WebhookEndpointStatusActive   WebhookEndpointStatus = "active"
	WebhookEndpointStatusDisabled WebhookEndpointStatus = "disabled"
)
