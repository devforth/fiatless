package publicapi

import (
	"errors"
	"net/http"

	"fiatless/internal/ops"
	"fiatless/internal/reqctx"
	"fiatless/internal/routes"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The operator's door for a deposit no decoder understood. Mounted on mainnet too.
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
	ExpectedDelta       string    `json:"expected_delta"`
	Reason              string    `json:"reason"`
	TxHash              string    `json:"tx_hash"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
}

type depositGapConflict struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	RequestID string `json:"request_id"`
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
		IncidentID: id, ExpectedDelta: payload.ExpectedDelta, Reason: payload.Reason, TxHash: payload.TxHash,
		ConsoleAuditEventID: payload.ConsoleAuditEventID, Operator: "operator:" + principal.KeyID(),
	})
	var refusal *ops.DepositGapRefusal
	switch {
	case errors.As(err, &refusal):
		var body depositGapConflict
		body.Error.Code, body.Error.Message = refusal.Code, refusal.Message
		body.RequestID = reqctx.RequestID(r.Context())
		return writeJSON(w, http.StatusConflict, body)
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
