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

// The operator's exit for a queued payout that can never be paid. Mounted on mainnet too.
type FailPayoutHandler struct {
	db *gorm.DB
}

func NewFailPayoutHandler(db *gorm.DB) *FailPayoutHandler {
	return &FailPayoutHandler{db: db}
}

func (h *FailPayoutHandler) Register(router *routes.Router) {
	router.Handle("POST /api/v1/admin/withdrawals/{id}/fail", adaptError(h.Fail))
}

type failPayoutConflict struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	RequestID string `json:"request_id"`
}

type failPayoutRequest struct {
	Reason              string    `json:"reason"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
}

func (h *FailPayoutHandler) Fail(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var payload failPayoutRequest
	if err := decodeStrictJSON(w, r, &payload); err != nil {
		return err
	}
	// The console's door: the person is read from its audit row, never taken from the key.
	if payload.ConsoleAuditEventID == uuid.Nil {
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, "console_audit_event_id is required", nil)
	}
	if h.db == nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", nil)
	}
	failed, err := ops.FailPayout(r.Context(), h.db, ops.FailPayoutRequest{
		WithdrawalID: id, Reason: payload.Reason, ConsoleAuditEventID: payload.ConsoleAuditEventID,
		Operator: "operator:" + principal.KeyID(),
	})
	var refusal *ops.FailPayoutRefusal
	switch {
	case errors.As(err, &refusal):
		var body failPayoutConflict
		body.Error.Code, body.Error.Message = refusal.Code, refusal.Message
		body.RequestID = reqctx.RequestID(r.Context())
		return writeJSON(w, http.StatusConflict, body)
	case errors.Is(err, ops.ErrInvalidFailPayout):
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, err.Error(), err)
	case errors.Is(err, ops.ErrFailPayoutNotFound):
		return apiError(http.StatusNotFound, errorCodeNotFound, "no such withdrawal", err)
	case err != nil:
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
	}
	return writeJSON(w, http.StatusOK, failed)
}
