package publicapi

import (
	"errors"
	"net/http"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/routes"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The operator's door for a deposit no decoder understood.
type DepositGapHandler struct {
	db *gorm.DB
}

func NewDepositGapHandler(db *gorm.DB) *DepositGapHandler {
	return &DepositGapHandler{db: db}
}

func (h *DepositGapHandler) Register(router *routes.Router) {
	router.Handle("POST /api/v1/admin/deposit-gaps/{id}/credit", adaptError(h.Credit))
}

type creditDepositGapRequest struct {
	ExpectedGap         string    `json:"expected_gap"`
	Reason              string    `json:"reason"`
	TxHash              string    `json:"tx_hash"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
}

func (h *DepositGapHandler) Credit(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var payload creditDepositGapRequest
	if err := decodeStrictJSON(w, r, &payload); err != nil {
		return err
	}
	if h.db == nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", nil)
	}
	credit, credited, err := ops.CreditDepositGap(r.Context(), h.db, ops.CreditDepositGapRequest{
		IncidentID: id, ExpectedDelta: payload.ExpectedGap, Reason: payload.Reason, TxHash: payload.TxHash,
		ConsoleAuditEventID: payload.ConsoleAuditEventID, Operator: "operator:" + principal.KeyID(),
	})
	var refusal *ops.DepositGapRefusal
	switch {
	case errors.As(err, &refusal):
		return refuse(w, r, refusalDetail{Code: refusal.Code, Message: refusal.Message})
	case errors.Is(err, ops.ErrInvalidDepositGapCredit):
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, err.Error(), err)
	case errors.Is(err, ops.ErrDepositGapNotFound):
		return apiError(http.StatusNotFound, errorCodeNotFound, "no such deposit gap", err)
	case err != nil:
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
	}
	status := http.StatusOK
	if credited {
		status = http.StatusCreated
	}
	return writeJSON(w, status, credit)
}
