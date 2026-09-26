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

// The operator's exit for an EVM payout whose nonce another transaction took. Mounted on mainnet too.
type ConsumedPayoutHandler struct {
	db *gorm.DB
}

func NewConsumedPayoutHandler(db *gorm.DB) *ConsumedPayoutHandler {
	return &ConsumedPayoutHandler{db: db}
}

func (h *ConsumedPayoutHandler) Register(router *routes.Router) {
	router.Handle("POST /api/v1/admin/withdrawals/{id}/fail-consumed-nonce", adaptError(h.Fail))
}

type consumedPayoutConflict struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	RequestID string `json:"request_id"`
}

type failConsumedPayoutRequest struct {
	Reason                  string    `json:"reason"`
	ConsumerIsNotThisPayout bool      `json:"consumer_is_not_this_payout"`
	ConsoleAuditEventID     uuid.UUID `json:"console_audit_event_id"`
}

func (h *ConsumedPayoutHandler) Fail(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var payload failConsumedPayoutRequest
	if err := decodeStrictJSON(w, r, &payload); err != nil {
		return err
	}
	if h.db == nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", nil)
	}
	failed, err := ops.FailConsumedPayout(r.Context(), h.db, ops.FailConsumedPayoutRequest{
		WithdrawalID: id, Reason: payload.Reason, ConsumerIsNotThisPayout: payload.ConsumerIsNotThisPayout,
		ConsoleAuditEventID: payload.ConsoleAuditEventID, Operator: "operator:" + principal.KeyID(),
	})
	var refusal *ops.ConsumedPayoutRefusal
	switch {
	case errors.As(err, &refusal):
		var body consumedPayoutConflict
		body.Error.Code, body.Error.Message = refusal.Code, refusal.Message
		body.RequestID = reqctx.RequestID(r.Context())
		return writeJSON(w, http.StatusConflict, body)
	case errors.Is(err, ops.ErrInvalidConsumedPayout):
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, err.Error(), err)
	case errors.Is(err, ops.ErrConsumedPayoutNotFound):
		return apiError(http.StatusNotFound, errorCodeNotFound, "no such withdrawal", err)
	case err != nil:
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
	}
	return writeJSON(w, http.StatusOK, failed)
}
