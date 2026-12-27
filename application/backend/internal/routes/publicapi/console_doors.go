package publicapi

import (
	"errors"
	"net/http"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/routes"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The console's doors that replaced CLI commands: clearing a halt, skipping an unreadable transaction, raising a deposit
// index, resuming a wallet's history, an asset's deposits and payouts, holding payout sends, sending a payout an outside
// transaction seemed to pay, ending a stuck payout as paid or as not paid, filling an empty treasury nonce, and taking a
// deposit gap's credit back. Each takes the person from the audit row the console wrote first, never from the key.
type ConsoleDoorsHandler struct {
	db *gorm.DB
}

func NewConsoleDoorsHandler(db *gorm.DB) *ConsoleDoorsHandler {
	return &ConsoleDoorsHandler{db: db}
}

func (h *ConsoleDoorsHandler) Register(router *routes.Router) {
	router.Handle("POST /api/v1/admin/networks/{network_id}/clear-halt", adaptError(h.ClearHalt))
	router.Handle("POST /api/v1/admin/networks/{network_id}/skip-unreadable", adaptError(h.SkipUnreadable))
	router.Handle("POST /api/v1/admin/networks/{network_id}/deposit-index", adaptError(h.RaiseDepositIndex))
	router.Handle("POST /api/v1/admin/wallets/{id}/resume-history", adaptError(h.ResumeHistory))
	router.Handle("POST /api/v1/admin/assets/{asset_id}/capability", adaptError(h.SetCapability))
	router.Handle("GET /api/v1/admin/payout-sends", adaptError(h.PayoutSends))
	router.Handle("POST /api/v1/admin/payout-sends", adaptError(h.SetPayoutSends))
	router.Handle("POST /api/v1/admin/payouts/{id}/release", adaptError(h.ReleasePayout))
	router.Handle("POST /api/v1/admin/payouts/{id}/paid-by", adaptError(h.PayoutPaidBy))
	router.Handle("POST /api/v1/admin/payouts/{id}/fail", adaptError(h.FailPayout))
	router.Handle("POST /api/v1/admin/payouts/{id}/fill-nonce-gap", adaptError(h.FillNonceGap))
	router.Handle("POST /api/v1/admin/deposit-gaps/{id}/reverse-credit", adaptError(h.ReverseGapCredit))
}

type consoleDoorRequest struct {
	Reason              string    `json:"reason"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
}

type skipUnreadableRequest struct {
	BlockHash               string    `json:"block_hash"`
	TxHash                  string    `json:"tx_hash"`
	NothingLeftOwnAddresses bool      `json:"nothing_left_own_addresses"`
	Reason                  string    `json:"reason"`
	ConsoleAuditEventID     uuid.UUID `json:"console_audit_event_id"`
}

type raiseDepositIndexRequest struct {
	Index               int64     `json:"index"`
	Reason              string    `json:"reason"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
}

type assetCapabilityRequest struct {
	Capability          string    `json:"capability"`
	Enabled             *bool     `json:"enabled"`
	Reason              string    `json:"reason"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
}

type payoutSendsRequest struct {
	Held                *bool     `json:"held"`
	Reason              string    `json:"reason"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
}

type payoutPaidByRequest struct {
	TxHash              string    `json:"tx_hash"`
	Reason              string    `json:"reason"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
}

type failPayoutRequest struct {
	CheckedNotPaid      bool      `json:"checked_not_paid"`
	NotPaidBy           []string  `json:"not_paid_by"`
	Reason              string    `json:"reason"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
}

type fillNonceGapRequest struct {
	Nonce               string    `json:"nonce"`
	Reason              string    `json:"reason"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
}

type reverseGapCreditRequest struct {
	CreditID            uuid.UUID `json:"credit_id"`
	ExpectedExcess      string    `json:"expected_excess"`
	Reason              string    `json:"reason"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
}

// The key that called, the body read strictly, and the console's audit row named.
func (h *ConsoleDoorsHandler) door(w http.ResponseWriter, r *http.Request, payload any, event *uuid.UUID) (string, error) {
	w.Header().Set("Cache-Control", "no-store")
	principal, err := principalFromRequest(r)
	if err != nil {
		return "", err
	}
	if err := decodeStrictJSON(w, r, payload); err != nil {
		return "", err
	}
	if *event == uuid.Nil {
		return "", fieldError("console_audit_event_id", "console_audit_event_id is required", nil)
	}
	if h.db == nil {
		return "", apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", nil)
	}
	return "operator:" + principal.KeyID(), nil
}

func pathUUID(r *http.Request, name string) (uuid.UUID, error) {
	id, err := parseNonzeroUUID(r.PathValue(name))
	if err != nil {
		return uuid.Nil, invalidField(name, err)
	}
	return id, nil
}

// A door's answer, or the status its error names.
func (h *ConsoleDoorsHandler) answer(w http.ResponseWriter, r *http.Request, value any, err error) error {
	var refusal *ops.DoorRefusal
	switch {
	case errors.As(err, &refusal):
		return refuse(w, r, refusalDetail{Code: refusal.Code, Message: refusal.Message})
	case errors.Is(err, ops.ErrInvalidConsoleDoor):
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, err.Error(), err)
	case errors.Is(err, ops.ErrConsoleDoorNotFound):
		return apiError(http.StatusNotFound, errorCodeNotFound, "not found", err)
	case err != nil:
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
	}
	return writeJSON(w, http.StatusOK, value)
}

func (h *ConsoleDoorsHandler) ClearHalt(w http.ResponseWriter, r *http.Request) error {
	network, err := pathUUID(r, "network_id")
	if err != nil {
		return err
	}
	var payload consoleDoorRequest
	key, err := h.door(w, r, &payload, &payload.ConsoleAuditEventID)
	if err != nil {
		return err
	}
	cleared, err := ops.ClearHalt(r.Context(), h.db, ops.ClearHaltRequest{NetworkID: network,
		Operator: key, Reason: payload.Reason, ConsoleAuditEventID: payload.ConsoleAuditEventID})
	return h.answer(w, r, cleared, err)
}

func (h *ConsoleDoorsHandler) SkipUnreadable(w http.ResponseWriter, r *http.Request) error {
	network, err := pathUUID(r, "network_id")
	if err != nil {
		return err
	}
	var payload skipUnreadableRequest
	key, err := h.door(w, r, &payload, &payload.ConsoleAuditEventID)
	if err != nil {
		return err
	}
	skipped, err := ops.SkipUnreadable(r.Context(), h.db, ops.SkipUnreadableRequest{NetworkID: network,
		BlockHash: payload.BlockHash, TxHash: payload.TxHash, NothingLeftOwnAddresses: payload.NothingLeftOwnAddresses,
		Operator: key, Reason: payload.Reason, ConsoleAuditEventID: payload.ConsoleAuditEventID})
	return h.answer(w, r, skipped, err)
}

func (h *ConsoleDoorsHandler) RaiseDepositIndex(w http.ResponseWriter, r *http.Request) error {
	network, err := pathUUID(r, "network_id")
	if err != nil {
		return err
	}
	var payload raiseDepositIndexRequest
	key, err := h.door(w, r, &payload, &payload.ConsoleAuditEventID)
	if err != nil {
		return err
	}
	raised, err := ops.RaiseDepositIndex(r.Context(), h.db, ops.RaiseDepositIndexRequest{NetworkID: network,
		Index: payload.Index, Operator: key, Reason: payload.Reason, ConsoleAuditEventID: payload.ConsoleAuditEventID})
	return h.answer(w, r, raised, err)
}

func (h *ConsoleDoorsHandler) ResumeHistory(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var payload consoleDoorRequest
	key, err := h.door(w, r, &payload, &payload.ConsoleAuditEventID)
	if err != nil {
		return err
	}
	resumed, err := ops.ResumeWalletHistory(r.Context(), h.db, ops.ResumeHistoryRequest{WalletID: id,
		Operator: key, Reason: payload.Reason, ConsoleAuditEventID: payload.ConsoleAuditEventID})
	return h.answer(w, r, resumed, err)
}

func (h *ConsoleDoorsHandler) SetCapability(w http.ResponseWriter, r *http.Request) error {
	asset, err := pathUUID(r, "asset_id")
	if err != nil {
		return err
	}
	var payload assetCapabilityRequest
	key, err := h.door(w, r, &payload, &payload.ConsoleAuditEventID)
	if err != nil {
		return err
	}
	if payload.Enabled == nil {
		return fieldError("enabled", "enabled is required", nil)
	}
	changed, err := ops.SetAssetCapability(r.Context(), h.db, ops.SetAssetCapabilityRequest{ChainAssetID: asset,
		Capability: payload.Capability, Enabled: *payload.Enabled, Operator: key,
		Reason: payload.Reason, ConsoleAuditEventID: payload.ConsoleAuditEventID})
	return h.answer(w, r, changed, err)
}

func (h *ConsoleDoorsHandler) PayoutSends(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	if _, err := principalFromRequest(r); err != nil {
		return err
	}
	if h.db == nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", nil)
	}
	sends, err := ops.ReadPayoutSends(r.Context(), h.db)
	return h.answer(w, r, sends, err)
}

func (h *ConsoleDoorsHandler) SetPayoutSends(w http.ResponseWriter, r *http.Request) error {
	var payload payoutSendsRequest
	key, err := h.door(w, r, &payload, &payload.ConsoleAuditEventID)
	if err != nil {
		return err
	}
	if payload.Held == nil {
		return fieldError("held", "held is required", nil)
	}
	sends, err := ops.SetPayoutSends(r.Context(), h.db, ops.PayoutSendHoldRequest{Held: *payload.Held,
		Operator: key, Reason: payload.Reason,
		ConsoleAuditEventID: payload.ConsoleAuditEventID})
	return h.answer(w, r, sends, err)
}

func (h *ConsoleDoorsHandler) ReleasePayout(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var payload consoleDoorRequest
	key, err := h.door(w, r, &payload, &payload.ConsoleAuditEventID)
	if err != nil {
		return err
	}
	released, err := ops.ReleaseRepeatedPayout(r.Context(), h.db, ops.ReleaseRepeatedPayoutRequest{WithdrawalID: id,
		Operator: key, Reason: payload.Reason,
		ConsoleAuditEventID: payload.ConsoleAuditEventID})
	return h.answer(w, r, released, err)
}

func (h *ConsoleDoorsHandler) PayoutPaidBy(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var payload payoutPaidByRequest
	key, err := h.door(w, r, &payload, &payload.ConsoleAuditEventID)
	if err != nil {
		return err
	}
	paid, err := ops.PayoutPaidBy(r.Context(), h.db, ops.PaidByRequest{WithdrawalID: id, TxHash: payload.TxHash,
		Operator: key, Reason: payload.Reason,
		ConsoleAuditEventID: payload.ConsoleAuditEventID})
	return h.answer(w, r, paid, err)
}

func (h *ConsoleDoorsHandler) FailPayout(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var payload failPayoutRequest
	key, err := h.door(w, r, &payload, &payload.ConsoleAuditEventID)
	if err != nil {
		return err
	}
	failed, err := ops.FailPayout(r.Context(), h.db, ops.FailPayoutRequest{WithdrawalID: id,
		CheckedNotPaid: payload.CheckedNotPaid, NotPaidBy: payload.NotPaidBy,
		Operator: key, Reason: payload.Reason,
		ConsoleAuditEventID: payload.ConsoleAuditEventID})
	return h.answer(w, r, failed, err)
}

func (h *ConsoleDoorsHandler) FillNonceGap(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var payload fillNonceGapRequest
	key, err := h.door(w, r, &payload, &payload.ConsoleAuditEventID)
	if err != nil {
		return err
	}
	requested, err := ops.FillNonceGap(r.Context(), h.db, ops.FillNonceGapRequest{WithdrawalID: id, Nonce: payload.Nonce,
		Operator: key, Reason: payload.Reason,
		ConsoleAuditEventID: payload.ConsoleAuditEventID})
	return h.answer(w, r, requested, err)
}

func (h *ConsoleDoorsHandler) ReverseGapCredit(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var payload reverseGapCreditRequest
	key, err := h.door(w, r, &payload, &payload.ConsoleAuditEventID)
	if err != nil {
		return err
	}
	reversed, err := ops.ReverseGapCredit(r.Context(), h.db, ops.ReverseGapCreditRequest{IncidentID: id,
		CreditID: payload.CreditID, ExpectedExcess: payload.ExpectedExcess,
		Operator: key, Reason: payload.Reason,
		ConsoleAuditEventID: payload.ConsoleAuditEventID})
	return h.answer(w, r, reversed, err)
}
