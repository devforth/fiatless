package publicapi

import (
	"context"
	"net/http"
	"time"

	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	"fiatless/internal/webhooks/destination"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type registerWebhookEndpointRequest struct {
	URL                 string `json:"url"`
	Description         string `json:"description"`
	TransactionDetected *bool  `json:"transaction_detected"`
}

type disableWebhookEndpointRequest struct {
	ReasonCode string `json:"reason_code"`
}

type webhookEndpointResponse struct {
	ID                  string    `json:"id"`
	URL                 string    `json:"url"`
	Description         *string   `json:"description"`
	Status              string    `json:"status"`
	SecretVersion       int       `json:"secret_version"`
	DisabledReasonCode  *string   `json:"disabled_reason_code"`
	TransactionDetected bool      `json:"transaction_detected"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// Only the registering or rotating response; the secret is derived, never stored.
type webhookEndpointWithSecretResponse struct {
	webhookEndpointResponse
	Secret string `json:"secret"`
}

func toWebhookEndpointResponse(record repositories.WebhookEndpointRecord) webhookEndpointResponse {
	return webhookEndpointResponse{
		ID:                  record.ID.String(),
		URL:                 record.URL,
		Description:         record.Description,
		Status:              record.Status,
		SecretVersion:       record.SecretVersion,
		DisabledReasonCode:  record.DisabledReasonCode,
		TransactionDetected: record.TransactionDetected,
		CreatedAt:           record.CreatedAt.UTC(),
		UpdatedAt:           record.UpdatedAt.UTC(),
	}
}

// Re-registering a URL returns the endpoint without its secret: any manage key could read it so, unrecorded.
func (h *Handler) RegisterWebhookEndpoint(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	var request registerWebhookEndpointRequest
	if err := decodeStrictJSON(w, r, &request); err != nil {
		return err
	}
	record, created, err := h.store.RegisterWebhookEndpoint(
		r.Context(), repositories.RegisterWebhookEndpointParams{
			URL:                 request.URL,
			Description:         request.Description,
			RegisteredBy:        principal.KeyID(),
			TransactionDetected: request.TransactionDetected,
		})
	if err != nil {
		return err
	}
	if !created {
		return writeJSON(w, http.StatusOK, toWebhookEndpointResponse(record))
	}
	response, err := h.withDerivedSecret(record)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, response)
}

func (h *Handler) ListWebhookEndpoints(w http.ResponseWriter, r *http.Request) error {
	return listPage(h, w, r,
		func(ctx context.Context, cursor *repositories.PageCursor, limit int) ([]repositories.WebhookEndpointRecord, error) {
			return h.store.ListWebhookEndpoints(ctx, repositories.WebhookEndpointListQuery{Cursor: cursor, Limit: limit})
		},
		func(record repositories.WebhookEndpointRecord) (time.Time, uuid.UUID) {
			return record.CreatedAt, record.ID
		},
		toWebhookEndpointResponse,
	)
}

func (h *Handler) DisableWebhookEndpoint(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	endpointID, err := parseNonzeroUUID(r.PathValue("id"))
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
		r.Context(), endpointID, request.ReasonCode, principal.KeyID())
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toWebhookEndpointResponse(record))
}

// The previous secret stops working immediately.
func (h *Handler) RotateWebhookEndpointSecret(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	endpointID, err := parseNonzeroUUID(r.PathValue("id"))
	if err != nil {
		return invalidField("id", err)
	}
	record, err := h.store.RotateWebhookEndpointSecret(
		r.Context(), endpointID, principal.KeyID())
	if err != nil {
		return err
	}
	response, err := h.withDerivedSecret(record)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, response)
}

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

// status=failed is the dead-letter queue: never retried without an explicit replay.
func (h *Handler) ListWebhookDeliveries(w http.ResponseWriter, r *http.Request) error {
	if _, err := principalFromRequest(r); err != nil {
		return err
	}
	values, err := queryValues(r)
	if err != nil {
		return err
	}
	if err := validateQuery(values, "endpoint_id", "status"); err != nil {
		return err
	}
	page, err := parsePage(values)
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
		case "pending", "delivering", "delivered", "failed", "superseded":
		default:
			return invalidField("status", nil)
		}
		query.Status = raw
	}
	records, err := h.store.ListWebhookDeliveries(r.Context(), query)
	if err != nil {
		return err
	}
	records, next := paginate(records, page.Limit,
		func(record repositories.WebhookDeliveryRecord) (time.Time, uuid.UUID) {
			return record.CreatedAt, record.ID
		})
	responses := make([]webhookDeliveryResponse, 0, len(records))
	for _, record := range records {
		responses = append(responses, toWebhookDeliveryResponse(record))
	}
	return writeJSON(w, http.StatusOK, newPageEnvelope(responses, next))
}

func (h *Handler) ReplayWebhookDelivery(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	deliveryID, err := parseNonzeroUUID(r.PathValue("id"))
	if err != nil {
		return invalidField("id", err)
	}
	record, _, err := h.store.ReplayWebhookDelivery(
		r.Context(), deliveryID, principal.KeyID())
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toWebhookDeliveryResponse(record))
}

func (h *Handler) withDerivedSecret(
	record repositories.WebhookEndpointRecord,
) (webhookEndpointWithSecretResponse, error) {
	secret, err := h.webhookSigner.EndpointSecret(record.ID, record.SecretVersion)
	if err != nil {
		return webhookEndpointWithSecretResponse{}, err
	}
	return webhookEndpointWithSecretResponse{toWebhookEndpointResponse(record), secret}, nil
}

type WebhookPrivateAddressesHandler struct {
	db *gorm.DB
}

func NewWebhookPrivateAddressesHandler(db *gorm.DB) *WebhookPrivateAddressesHandler {
	return &WebhookPrivateAddressesHandler{db: db}
}

func (h *WebhookPrivateAddressesHandler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/admin/webhooks/private-addresses", adaptError(h.Get))
	router.Handle("POST /api/v1/admin/webhooks/private-addresses", adaptError(h.Set))
}

type webhookPrivateAddresses struct {
	BlockPrivateAddresses bool     `json:"block_private_addresses"`
	Allowlist             []string `json:"allowlist"`
}

type setWebhookPrivateAddressesRequest struct {
	BlockPrivateAddresses *bool    `json:"block_private_addresses"`
	Allowlist             []string `json:"allowlist"`
}

func (h *WebhookPrivateAddressesHandler) Get(w http.ResponseWriter, r *http.Request) error {
	if h.db == nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", nil)
	}
	setting, err := destination.Load(r.Context(), h.db)
	if err != nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
	}
	return writeJSON(w, http.StatusOK, webhookPrivateAddresses{setting.Block, setting.AllowlistText()})
}

// Replaces the whole setting; the console sends the list it shows with the switch.
func (h *WebhookPrivateAddressesHandler) Set(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	var request setWebhookPrivateAddressesRequest
	if err := decodeStrictJSON(w, r, &request); err != nil {
		return err
	}
	if request.BlockPrivateAddresses == nil {
		return fieldError("block_private_addresses", "block_private_addresses is required", nil)
	}
	if request.Allowlist == nil {
		return fieldError("allowlist", "allowlist is required; send [] for none", nil)
	}
	allowlist, err := destination.ParseAllowlist(request.Allowlist)
	if err != nil {
		return fieldError("allowlist", "allowlist: "+err.Error(), err)
	}
	if h.db == nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", nil)
	}
	setting := destination.PrivateAddresses{Block: *request.BlockPrivateAddresses, Allowlist: allowlist}
	if err := repositories.SetWebhookPrivateAddresses(r.Context(), h.db, setting,
		"operator:"+principal.KeyID()); err != nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
	}
	return writeJSON(w, http.StatusOK, webhookPrivateAddresses{setting.Block, setting.AllowlistText()})
}
