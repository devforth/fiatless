package publicapi

import (
	"errors"
	"net/http"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/routes"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The operator's door for what one payment left at many customer addresses.
type PaymentArrivalsHandler struct {
	db *gorm.DB
}

func NewPaymentArrivalsHandler(db *gorm.DB) *PaymentArrivalsHandler {
	return &PaymentArrivalsHandler{db: db}
}

func (h *PaymentArrivalsHandler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/admin/transactions/{id}/unrequested-arrivals", adaptError(h.Review))
	router.Handle("POST /api/v1/admin/transactions/{id}/unrequested-arrivals", adaptError(h.Resolve))
}

type resolvePaymentArrivalsRequest struct {
	AssetID             uuid.UUID `json:"asset_id"`
	Decision            string    `json:"decision"`
	Incidents           int       `json:"incidents"`
	Amount              string    `json:"amount"`
	Review              string    `json:"review"`
	Reason              string    `json:"reason"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
}

func (h *PaymentArrivalsHandler) Review(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	if err := refuseQuery(r); err != nil {
		return err
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	if h.db == nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", nil)
	}
	review, err := ops.ReviewPaymentArrivals(r.Context(), h.db, id)
	switch {
	case errors.Is(err, ops.ErrUnrequestedArrivalNotFound):
		return apiError(http.StatusNotFound, errorCodeNotFound, "no such transaction", err)
	case err != nil:
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
	}
	return writeJSON(w, http.StatusOK, review)
}

func (h *PaymentArrivalsHandler) Resolve(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var payload resolvePaymentArrivalsRequest
	if err := decodeStrictJSON(w, r, &payload); err != nil {
		return err
	}
	// The console's door: the person is read from its audit row, never taken from the key.
	if payload.ConsoleAuditEventID == uuid.Nil {
		return fieldError("console_audit_event_id", "console_audit_event_id is required", nil)
	}
	if h.db == nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", nil)
	}
	resolved, decided, err := ops.ResolvePaymentArrivals(r.Context(), h.db, ops.ResolvePaymentArrivalsRequest{
		TransactionID: id, ChainAssetID: payload.AssetID, Outcome: payload.Decision,
		ExpectedIncidents: payload.Incidents, ExpectedAmount: payload.Amount, Review: payload.Review,
		Operator: "operator:" + principal.KeyID(), Reason: payload.Reason,
		ConsoleAuditEventID: payload.ConsoleAuditEventID,
	})
	var refusal *ops.UnrequestedArrivalRefusal
	switch {
	case errors.As(err, &refusal):
		return refuse(w, r, refusalDetail{Code: refusal.Code, Message: refusal.Message})
	case errors.Is(err, ops.ErrInvalidUnrequestedArrival):
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, err.Error(), err)
	case errors.Is(err, ops.ErrUnrequestedArrivalNotFound):
		return apiError(http.StatusNotFound, errorCodeNotFound, "no such transaction", err)
	case err != nil:
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
	}
	status := http.StatusOK
	if decided {
		status = http.StatusCreated
	}
	return writeJSON(w, status, resolved)
}
