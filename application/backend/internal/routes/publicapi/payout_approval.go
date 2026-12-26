package publicapi

import (
	"errors"
	"net/http"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/routes"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The operator's payout approval: the install's mode and limits, and approving or rejecting a payout that waits.
type PayoutApprovalHandler struct {
	db *gorm.DB
	// RATES_ENABLED: without the collector no USD rate is fresh, so Auto holds every payout but USDT's and USDC's.
	ratesEnabled bool
}

func NewPayoutApprovalHandler(db *gorm.DB, ratesEnabled bool) *PayoutApprovalHandler {
	return &PayoutApprovalHandler{db: db, ratesEnabled: ratesEnabled}
}

func (h *PayoutApprovalHandler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/admin/payout-approval", adaptError(h.Settings))
	router.Handle("POST /api/v1/admin/payout-approval", adaptError(h.SetSettings))
	router.Handle("POST /api/v1/admin/payouts/{id}/approve", adaptError(h.decide(true)))
	router.Handle("POST /api/v1/admin/payouts/{id}/reject", adaptError(h.decide(false)))
}

type payoutApprovalSettings struct {
	Mode               models.PayoutApprovalMode `json:"mode"`
	Destination24hUSD  string                    `json:"destination_24h_usd"`
	InstallHourUSD     string                    `json:"install_hour_usd"`
	InstallDayUSD      string                    `json:"install_day_usd"`
	InstallHourPayouts int64                     `json:"install_hour_payouts"`
	InstallDayPayouts  int64                     `json:"install_day_payouts"`
	NewDestinations24h string                    `json:"new_destinations_24h_usd"`
	KnownAfterDays     int64                     `json:"known_after_days"`
	// The shipped limits stand: nobody has saved the settings yet.
	Defaults     bool       `json:"defaults"`
	RatesEnabled bool       `json:"rates_enabled"`
	By           *string    `json:"by"`
	At           *time.Time `json:"at"`
}

type setPayoutApprovalRequest struct {
	Mode                string    `json:"mode"`
	Destination24hUSD   string    `json:"destination_24h_usd"`
	InstallHourUSD      string    `json:"install_hour_usd"`
	InstallDayUSD       string    `json:"install_day_usd"`
	InstallHourPayouts  int64     `json:"install_hour_payouts"`
	InstallDayPayouts   int64     `json:"install_day_payouts"`
	NewDestinations24h  string    `json:"new_destinations_24h_usd"`
	KnownAfterDays      int64     `json:"known_after_days"`
	Reason              string    `json:"reason"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
}

type rejectPayoutRequest struct {
	consoleDoorRequest
	NotPaidBy []string `json:"not_paid_by"`
}

func (h *PayoutApprovalHandler) answer(w http.ResponseWriter, settings models.PayoutApprovalSettings) error {
	var at *time.Time
	if settings.ChangedAt != nil {
		changed := settings.ChangedAt.UTC()
		at = &changed
	}
	return writeJSON(w, http.StatusOK, payoutApprovalSettings{
		Mode: settings.Mode, Destination24hUSD: settings.Destination24hUSD.String(),
		InstallHourUSD: settings.InstallHourUSD.String(), InstallDayUSD: settings.InstallDayUSD.String(),
		InstallHourPayouts: settings.InstallHourPayouts, InstallDayPayouts: settings.InstallDayPayouts,
		NewDestinations24h: settings.NewDestinations24hUSD.String(), KnownAfterDays: settings.KnownAfterDays,
		Defaults: settings.ChangedBy == nil, RatesEnabled: h.ratesEnabled, By: settings.ChangedBy, At: at,
	})
}

func (h *PayoutApprovalHandler) Settings(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	if _, err := principalFromRequest(r); err != nil {
		return err
	}
	if h.db == nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", nil)
	}
	settings, err := ops.ReadPayoutApprovalSettings(r.Context(), h.db)
	if err != nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
	}
	return h.answer(w, settings)
}

func (h *PayoutApprovalHandler) SetSettings(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	var payload setPayoutApprovalRequest
	if err := decodeStrictJSON(w, r, &payload); err != nil {
		return err
	}
	if payload.ConsoleAuditEventID == uuid.Nil {
		return fieldError("console_audit_event_id", "console_audit_event_id is required", nil)
	}
	if h.db == nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", nil)
	}
	saved, err := ops.SetPayoutApprovalSettings(r.Context(), h.db, ops.PayoutApprovalSettingsRequest{
		Mode: payload.Mode, Destination24hUSD: payload.Destination24hUSD, InstallHourUSD: payload.InstallHourUSD,
		InstallDayUSD: payload.InstallDayUSD, InstallHourPayouts: payload.InstallHourPayouts,
		InstallDayPayouts: payload.InstallDayPayouts, NewDestinations24hUSD: payload.NewDestinations24h,
		KnownAfterDays: payload.KnownAfterDays, Reason: payload.Reason,
		Operator: "operator:" + principal.KeyID(), ConsoleAuditEventID: payload.ConsoleAuditEventID,
	})
	switch {
	case errors.Is(err, ops.ErrInvalidPayoutApproval):
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, err.Error(), err)
	case err != nil:
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
	}
	return h.answer(w, saved)
}

func (h *PayoutApprovalHandler) decide(approve bool) apiHandler {
	return func(w http.ResponseWriter, r *http.Request) error {
		w.Header().Set("Cache-Control", "no-store")
		principal, err := principalFromRequest(r)
		if err != nil {
			return err
		}
		id, err := pathID(r)
		if err != nil {
			return err
		}
		var payload rejectPayoutRequest
		body := any(&payload)
		if approve {
			body = &payload.consoleDoorRequest
		}
		if err := decodeStrictJSON(w, r, body); err != nil {
			return err
		}
		// The console's door: the person is read from its audit row, never taken from the key.
		if payload.ConsoleAuditEventID == uuid.Nil {
			return fieldError("console_audit_event_id", "console_audit_event_id is required", nil)
		}
		if h.db == nil {
			return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", nil)
		}
		decided, err := ops.DecidePayout(r.Context(), h.db, ops.PayoutDecisionRequest{
			WithdrawalID: id, Approve: approve, NotPaidBy: payload.NotPaidBy, Reason: payload.Reason,
			Operator: "operator:" + principal.KeyID(), ConsoleAuditEventID: payload.ConsoleAuditEventID,
		})
		var refusal *ops.DoorRefusal
		switch {
		case errors.As(err, &refusal):
			return refuse(w, r, refusalDetail{Code: refusal.Code, Message: refusal.Message})
		case errors.Is(err, ops.ErrInvalidPayoutApproval):
			return apiError(http.StatusBadRequest, errorCodeInvalidRequest, err.Error(), err)
		case errors.Is(err, ops.ErrPayoutApprovalNotFound):
			return apiError(http.StatusNotFound, errorCodeNotFound, "no such payout", err)
		case err != nil:
			return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
		}
		return writeJSON(w, http.StatusOK, decided)
	}
}
