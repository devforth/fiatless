package publicapi

import (
	"net/http"
	"time"

	"fiatless/internal/repositories"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
)

const (
	listWebhookEndpointsOperation  = "GET /api/v1/webhook-endpoints"
	listWebhookDeliveriesOperation = "GET /api/v1/webhook-deliveries"
)

type registerWebhookEndpointRequest struct {
	URL         string `json:"url"`
	Description string `json:"description"`
}

type disableWebhookEndpointRequest struct {
	ReasonCode string `json:"reason_code"`
}

type webhookEndpointResponse struct {
	ID                 string    `json:"id"`
	URL                string    `json:"url"`
	Description        *string   `json:"description"`
	Status             string    `json:"status"`
	SecretVersion      int       `json:"secret_version"`
	DisabledReasonCode *string   `json:"disabled_reason_code"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
	// Secret is present only on the response that produces it — registration
	// and rotation. It is derived, never stored, and cannot be read back.
	Secret string `json:"secret,omitempty"`
}

func toWebhookEndpointResponse(record repositories.WebhookEndpointRecord) webhookEndpointResponse {
	return webhookEndpointResponse{
		ID:                 record.ID.String(),
		URL:                record.URL,
		Description:        record.Description,
		Status:             record.Status,
		SecretVersion:      record.SecretVersion,
		DisabledReasonCode: record.DisabledReasonCode,
		CreatedAt:          record.CreatedAt.UTC(),
		UpdatedAt:          record.UpdatedAt.UTC(),
	}
}

// RegisterWebhookEndpoint returns the signing secret exactly once, in the
// response that creates or rotates it. Re-registering the same URL returns the
// existing endpoint together with its current secret, so a client that lost the
// response to a timeout can recover without creating a duplicate destination.
func (h *Handler) RegisterWebhookEndpoint(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	if err := h.requireWebhookSigner(); err != nil {
		return err
	}
	var request registerWebhookEndpointRequest
	if err := decodeStrictJSON(w, r, &request); err != nil {
		return err
	}
	record, created, err := h.store.RegisterWebhookEndpoint(
		r.Context(), principal.ProjectID(), repositories.RegisterWebhookEndpointParams{
			URL:          request.URL,
			Description:  request.Description,
			RegisteredBy: principal.KeyID(),
		})
	if err != nil {
		return err
	}
	response, err := h.withDerivedSecret(record)
	if err != nil {
		return err
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	return writeJSON(w, status, response)
}

func (h *Handler) ListWebhookEndpoints(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	values := r.URL.Query()
	if err := validateQuery(values); err != nil {
		return err
	}
	scope := cursorRequestScope(principal.ProjectID(), listWebhookEndpointsOperation, values)
	page, err := parsePage(values, h.cursors, scope, h.now())
	if err != nil {
		return err
	}
	records, err := h.store.ListWebhookEndpoints(
		r.Context(), principal.ProjectID(), repositories.WebhookEndpointListQuery{
			Cursor: page.Cursor,
			Limit:  page.Limit + 1,
		})
	if err != nil {
		return err
	}
	records, nextCursor, err := paginate(records, page.Limit, h.cursors, scope, h.now(),
		func(record repositories.WebhookEndpointRecord) (time.Time, uuid.UUID) {
			return record.CreatedAt, record.ID
		})
	if err != nil {
		return err
	}
	responses := make([]webhookEndpointResponse, 0, len(records))
	for _, record := range records {
		responses = append(responses, toWebhookEndpointResponse(record))
	}
	return writeJSON(w, http.StatusOK, newPageEnvelope(responses, nextCursor))
}

// DisableWebhookEndpoint is idempotent: disabling an already-disabled endpoint
// succeeds and returns its stored reason rather than overwriting it.
func (h *Handler) DisableWebhookEndpoint(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	endpointID, err := parseNonzeroUUID(mux.Vars(r)["id"])
	if err != nil {
		return invalidField("id", err)
	}
	var request disableWebhookEndpointRequest
	if r.ContentLength != 0 {
		if err := decodeStrictJSON(w, r, &request); err != nil {
			return err
		}
	}
	record, err := h.store.DisableWebhookEndpoint(
		r.Context(), principal.ProjectID(), endpointID, request.ReasonCode)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toWebhookEndpointResponse(record))
}

// RotateWebhookEndpointSecret invalidates the previous secret immediately. The
// new secret appears only in this response.
func (h *Handler) RotateWebhookEndpointSecret(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	if err := h.requireWebhookSigner(); err != nil {
		return err
	}
	endpointID, err := parseNonzeroUUID(mux.Vars(r)["id"])
	if err != nil {
		return invalidField("id", err)
	}
	record, err := h.store.RotateWebhookEndpointSecret(
		r.Context(), principal.ProjectID(), endpointID)
	if err != nil {
		return err
	}
	response, err := h.withDerivedSecret(record)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, response)
}

// webhookDeliveryResponse is the delivery evidence, not the payload: the event
// body is what the endpoint was sent and the endpoint's response body is never
// stored at all. `last_status_code` and `last_error_code` are the whole of what
// the receiver told us.
type webhookDeliveryResponse struct {
	ID               string     `json:"id"`
	EndpointID       string     `json:"endpoint_id"`
	EventID          string     `json:"event_id"`
	EventType        string     `json:"event_type"`
	Status           string     `json:"status"`
	AttemptCount     int        `json:"attempt_count"`
	MaxAttempts      int        `json:"max_attempts"`
	LastStatusCode   *int       `json:"last_status_code"`
	LastErrorCode    *string    `json:"last_error_code"`
	LastAttemptAt    *time.Time `json:"last_attempt_at"`
	NextAttemptAt    *time.Time `json:"next_attempt_at"`
	DeliveredAt      *time.Time `json:"delivered_at"`
	TerminalAt       *time.Time `json:"terminal_at"`
	ReplayGeneration int        `json:"replay_generation"`
	ReplayedFrom     *string    `json:"replayed_from_delivery_id"`
	OccurredAt       time.Time  `json:"occurred_at"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

func toWebhookDeliveryResponse(record repositories.WebhookDeliveryRecord) webhookDeliveryResponse {
	response := webhookDeliveryResponse{
		ID:               record.ID.String(),
		EndpointID:       record.EndpointID.String(),
		EventID:          record.EventID.String(),
		EventType:        record.EventType,
		Status:           record.Status,
		AttemptCount:     record.AttemptCount,
		MaxAttempts:      record.MaxAttempts,
		LastStatusCode:   record.LastStatusCode,
		LastErrorCode:    record.LastErrorCode,
		LastAttemptAt:    utcOrNil(record.LastAttemptAt),
		NextAttemptAt:    utcOrNil(record.NextAttemptAt),
		DeliveredAt:      utcOrNil(record.DeliveredAt),
		TerminalAt:       utcOrNil(record.TerminalAt),
		ReplayGeneration: record.ReplayGeneration,
		OccurredAt:       record.OccurredAt.UTC(),
		CreatedAt:        record.CreatedAt.UTC(),
		UpdatedAt:        record.UpdatedAt.UTC(),
	}
	if record.ReplayedFromDeliveryID != nil {
		source := record.ReplayedFromDeliveryID.String()
		response.ReplayedFrom = &source
	}
	return response
}

func utcOrNil(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	utc := value.UTC()
	return &utc
}

// ListWebhookDeliveries makes delivery observable. `status=failed` is the
// dead-letter queue: those deliveries have exhausted their bounded attempts
// and will never be retried without an explicit replay.
func (h *Handler) ListWebhookDeliveries(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	values := r.URL.Query()
	if err := validateQuery(values, "endpoint_id", "status"); err != nil {
		return err
	}
	scope := cursorRequestScope(principal.ProjectID(), listWebhookDeliveriesOperation, values)
	page, err := parsePage(values, h.cursors, scope, h.now())
	if err != nil {
		return err
	}
	query := repositories.WebhookDeliveryListQuery{Cursor: page.Cursor, Limit: page.Limit + 1}
	if raw, ok := singleQueryValue(values, "endpoint_id"); ok {
		endpointID, err := parseNonzeroUUID(raw)
		if err != nil {
			return invalidField("endpoint_id", err)
		}
		query.EndpointID = &endpointID
	}
	if raw, ok := singleQueryValue(values, "status"); ok {
		switch raw {
		case "pending", "delivering", "delivered", "failed":
		default:
			return invalidField("status", nil)
		}
		query.Status = raw
	}
	records, err := h.store.ListWebhookDeliveries(r.Context(), principal.ProjectID(), query)
	if err != nil {
		return err
	}
	records, nextCursor, err := paginate(records, page.Limit, h.cursors, scope, h.now(),
		func(record repositories.WebhookDeliveryRecord) (time.Time, uuid.UUID) {
			return record.CreatedAt, record.ID
		})
	if err != nil {
		return err
	}
	responses := make([]webhookDeliveryResponse, 0, len(records))
	for _, record := range records {
		responses = append(responses, toWebhookDeliveryResponse(record))
	}
	return writeJSON(w, http.StatusOK, newPageEnvelope(responses, nextCursor))
}

// ReplayWebhookDelivery re-dispatches one dead-lettered delivery and is safe to
// call twice: the second call returns the replay the first call created and
// queues nothing further. It answers 200 in both cases, because "the replay
// exists" is the outcome the caller asked for either way; `replay_generation`
// and `replayed_from_delivery_id` identify which replay it is.
func (h *Handler) ReplayWebhookDelivery(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	if err := h.requireWebhookSigner(); err != nil {
		return err
	}
	deliveryID, err := parseNonzeroUUID(mux.Vars(r)["id"])
	if err != nil {
		return invalidField("id", err)
	}
	record, _, err := h.store.ReplayWebhookDelivery(
		r.Context(), principal.ProjectID(), deliveryID, principal.KeyID())
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toWebhookDeliveryResponse(record))
}

func (h *Handler) requireWebhookSigner() error {
	if h.webhookSigner == nil {
		return apiError(http.StatusServiceUnavailable, errorCodeWebhooksUnavailable,
			"webhook delivery is not configured for this deployment", nil)
	}
	return nil
}

func (h *Handler) withDerivedSecret(
	record repositories.WebhookEndpointRecord,
) (webhookEndpointResponse, error) {
	response := toWebhookEndpointResponse(record)
	secret, err := h.webhookSigner.EndpointSecret(record.ID, record.SecretVersion)
	if err != nil {
		return webhookEndpointResponse{}, err
	}
	response.Secret = secret
	return response, nil
}
