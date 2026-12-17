package publicapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/webhooks/destination"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A member left out keeps its value; events null is every type, one a later release adds included.
type webhookEndpointSettingsRequest struct {
	Description *string         `json:"description"`
	Events      json.RawMessage `json:"events"`
}

type registerWebhookEndpointRequest struct {
	URL string `json:"url"`
	webhookEndpointSettingsRequest
}

func (request webhookEndpointSettingsRequest) settings() (repositories.WebhookEndpointSettings, error) {
	var settings repositories.WebhookEndpointSettings
	if len(request.Events) > 0 {
		var events []string
		if err := json.Unmarshal(request.Events, &events); err != nil {
			return settings, fieldError("events", "events must be a list of event types, or null for every type", err)
		}
		settings.Events = &events
	}
	if request.Description != nil {
		description := strings.TrimSpace(*request.Description)
		if description != "" {
			if err := routes.PlainValue(description, 255); err != nil {
				return settings, fieldError("description", "description must be at most 255 characters, with no "+
					"control, format, line separator or replacement character", err)
			}
		}
		settings.Description = &description
	}
	return settings, nil
}

type webhookEndpointResponse struct {
	ID          string  `json:"id"`
	URL         string  `json:"url"`
	Description *string `json:"description"`
	Status      string  `json:"status"`
	// Nil for every type, one a later release adds included.
	Events    *[]string `json:"events"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Only the registering or rotating response; the secret is derived, never stored.
type webhookEndpointWithSecretResponse struct {
	webhookEndpointResponse
	Secret string `json:"secret"`
}

func toWebhookEndpointResponse(record repositories.WebhookEndpointRecord) webhookEndpointResponse {
	response := webhookEndpointResponse{
		ID:          record.ID.String(),
		URL:         record.URL,
		Description: record.Description,
		Status:      record.Status,
		CreatedAt:   record.CreatedAt.UTC(),
		UpdatedAt:   record.UpdatedAt.UTC(),
	}
	if record.Events != nil {
		response.Events = (*[]string)(&record.Events)
	}
	return response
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
	settings, err := request.settings()
	if err != nil {
		return err
	}
	record, created, err := h.store.RegisterWebhookEndpoint(
		r.Context(), repositories.RegisterWebhookEndpointParams{
			URL:                     request.URL,
			RegisteredBy:            principal.KeyID(),
			WebhookEndpointSettings: settings,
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
	w.Header().Set("Cache-Control", "no-store")
	return writeJSON(w, http.StatusCreated, response)
}

func (h *Handler) ListWebhookEndpoints(w http.ResponseWriter, r *http.Request) error {
	if _, err := principalFromRequest(r); err != nil {
		return err
	}
	values, err := queryValues(r)
	if err != nil {
		return err
	}
	if err := validateQuery(values, "status"); err != nil {
		return err
	}
	page, err := parsePage(values)
	if err != nil {
		return err
	}
	query := repositories.WebhookEndpointListQuery{Cursor: page.Cursor, Limit: page.Limit + 1}
	if raw, ok := singleQueryValue(values, "status"); ok {
		if raw != "active" && raw != "disabled" {
			return fieldError("status", "status must be active or disabled", nil)
		}
		query.Status = raw
	}
	records, err := h.store.ListWebhookEndpoints(r.Context(), query)
	if err != nil {
		return err
	}
	records, next := paginate(records, page.Limit,
		func(record repositories.WebhookEndpointRecord) (time.Time, uuid.UUID) {
			return record.CreatedAt, record.ID
		})
	responses := make([]webhookEndpointResponse, 0, len(records))
	for _, record := range records {
		responses = append(responses, toWebhookEndpointResponse(record))
	}
	return writeJSON(w, http.StatusOK, newPageEnvelope(responses, next))
}

func (h *Handler) UpdateWebhookEndpoint(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	endpointID, err := pathID(r)
	if err != nil {
		return err
	}
	var request webhookEndpointSettingsRequest
	if err := decodeStrictJSON(w, r, &request); err != nil {
		return err
	}
	settings, err := request.settings()
	if err != nil {
		return err
	}
	if settings.Description == nil && settings.Events == nil {
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, "send description, events or both", nil)
	}
	record, err := h.store.UpdateWebhookEndpoint(r.Context(), endpointID, settings, principal.KeyID())
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toWebhookEndpointResponse(record))
}

func (h *Handler) DisableWebhookEndpoint(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	endpointID, err := pathID(r)
	if err != nil {
		return err
	}
	record, err := h.store.DisableWebhookEndpoint(r.Context(), endpointID, principal.KeyID())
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
	endpointID, err := pathID(r)
	if err != nil {
		return err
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
	w.Header().Set("Cache-Control", "no-store")
	return writeJSON(w, http.StatusOK, response)
}

func (h *Handler) SendWebhookTestEvent(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	endpointID, err := pathID(r)
	if err != nil {
		return err
	}
	record, err := h.store.SendWebhookTestEvent(r.Context(), endpointID, principal.KeyID())
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, toWebhookDeliveryResponse(record))
}

// The event a delivery sends, as a list row names it.
type webhookDeliveryEventResponse struct {
	ID         string    `json:"id"`
	Type       string    `json:"type"`
	OccurredAt time.Time `json:"occurred_at"`
}

// A delivery's own fields, which a list row and a single read share.
type webhookDeliveryFields struct {
	ID             string     `json:"id"`
	EndpointID     string     `json:"endpoint_id"`
	Status         string     `json:"status"`
	AttemptCount   int        `json:"attempt_count"`
	LastStatusCode *int       `json:"last_status_code"`
	LastErrorCode  *string    `json:"last_error_code"`
	LastAttemptAt  *time.Time `json:"last_attempt_at"`
	NextAttemptAt  *time.Time `json:"next_attempt_at"`
	CompletedAt    *time.Time `json:"completed_at"`
	ReplayedFrom   *string    `json:"replayed_from_delivery_id"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

type webhookDeliveryResponse struct {
	webhookDeliveryFields
	Event webhookDeliveryEventResponse `json:"event"`
}

// getWebhookDelivery: the event is the body exactly as each attempt sends it.
type webhookDeliveryDetailResponse struct {
	webhookDeliveryFields
	Event json.RawMessage `json:"event"`
}

func toWebhookDeliveryResponse(record repositories.WebhookDeliveryRecord) webhookDeliveryResponse {
	return webhookDeliveryResponse{webhookDeliveryFieldsOf(record), webhookDeliveryEventResponse{
		ID: record.EventID.String(), Type: record.EventType, OccurredAt: record.OccurredAt.UTC(),
	}}
}

func webhookDeliveryFieldsOf(record repositories.WebhookDeliveryRecord) webhookDeliveryFields {
	fields := webhookDeliveryFields{
		ID:             record.ID.String(),
		EndpointID:     record.EndpointID.String(),
		Status:         record.Status,
		AttemptCount:   record.AttemptCount,
		LastStatusCode: record.LastStatusCode,
		LastErrorCode:  record.LastErrorCode,
		LastAttemptAt:  utcOrNil(record.LastAttemptAt),
		NextAttemptAt:  utcOrNil(record.NextAttemptAt),
		CompletedAt:    utcOrNil(record.CompletedAt),
		CreatedAt:      record.CreatedAt.UTC(),
		UpdatedAt:      record.UpdatedAt.UTC(),
	}
	if record.ReplayedFromDeliveryID != nil {
		source := record.ReplayedFromDeliveryID.String()
		fields.ReplayedFrom = &source
	}
	return fields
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
	if err := validateQuery(values, "endpoint_id", "event_id", "event_type", "status"); err != nil {
		return err
	}
	page, err := parsePage(values)
	if err != nil {
		return err
	}
	query := repositories.WebhookDeliveryListQuery{Cursor: page.Cursor, Limit: page.Limit + 1}
	for field, target := range map[string]**uuid.UUID{"endpoint_id": &query.EndpointID, "event_id": &query.EventID} {
		if raw, ok := singleQueryValue(values, field); ok {
			id, err := parseNonzeroUUID(raw)
			if err != nil {
				return invalidField(field, err)
			}
			*target = &id
		}
	}
	if raw, ok := singleQueryValue(values, "event_type"); ok {
		query.EventType = raw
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

func (h *Handler) GetWebhookDelivery(w http.ResponseWriter, r *http.Request) error {
	if _, err := principalFromRequest(r); err != nil {
		return err
	}
	if err := refuseQuery(r); err != nil {
		return err
	}
	deliveryID, err := pathID(r)
	if err != nil {
		return err
	}
	detail, err := h.store.GetWebhookDelivery(r.Context(), deliveryID)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, webhookDeliveryDetailResponse{
		webhookDeliveryFieldsOf(detail.WebhookDeliveryRecord), json.RawMessage(detail.Body),
	})
}

// 201 when this call made the replay, 200 when it returns the one an earlier call made.
func (h *Handler) ReplayWebhookDelivery(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	deliveryID, err := pathID(r)
	if err != nil {
		return err
	}
	record, created, err := h.store.ReplayWebhookDelivery(
		r.Context(), deliveryID, principal.KeyID())
	if err != nil {
		return err
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	return writeJSON(w, status, toWebhookDeliveryResponse(record))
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
