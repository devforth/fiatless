package publicapi

import (
	"net/http"
	"time"

	"fiatless/internal/repositories"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
)

const listWebhookEndpointsOperation = "GET /api/v1/webhook-endpoints"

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
