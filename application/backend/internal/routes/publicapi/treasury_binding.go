package publicapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/ops"
	"fiatless/internal/reqctx"
	"fiatless/internal/routes"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Each network's treasury binding against the seed this process holds, and the door that re-binds a halted one.
// Mounted on mainnet too.
type TreasuryBindingHandler struct {
	db    *gorm.DB
	halts func() []provisioning.TreasuryHalt
}

func NewTreasuryBindingHandler(db *gorm.DB, halts func() []provisioning.TreasuryHalt) *TreasuryBindingHandler {
	return &TreasuryBindingHandler{db: db, halts: halts}
}

func (h *TreasuryBindingHandler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/admin/treasury-bindings", adaptError(h.List))
	router.Handle("POST /api/v1/admin/treasury-bindings/{id}/rebind", adaptError(h.Rebind))
}

const (
	bindingBound          = "bound"
	bindingHalted         = "halted"
	bindingPendingRestart = "restart_pending"
)

type treasuryRebind struct {
	Revision        int              `json:"revision"`
	PreviousAddress string           `json:"previous_address"`
	Address         string           `json:"address"`
	At              time.Time        `json:"at"`
	By              string           `json:"by"`
	LeftBehind      []ops.LeftBehind `json:"left_behind"`
}

type treasuryBinding struct {
	NetworkID uuid.UUID `json:"network_id"`
	// bound: this seed derives it; halted: it derives derived_address instead; restart_pending: re-bound to
	// derived_address, which the network uses once the api restarts.
	State          string          `json:"state"`
	BoundAddress   string          `json:"bound_address"`
	DerivedAddress *string         `json:"derived_address"`
	LastRebind     *treasuryRebind `json:"last_rebind"`
}

type treasuryBindingsResponse struct {
	Networks []treasuryBinding `json:"networks"`
}

type rebindTreasuryRequest struct {
	TypedSuffix         string    `json:"typed_suffix"`
	Reason              string    `json:"reason"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
}

type rebindConflict struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	RequestID string `json:"request_id"`
}

func (h *TreasuryBindingHandler) halted() map[uuid.UUID]provisioning.TreasuryHalt {
	halts := map[uuid.UUID]provisioning.TreasuryHalt{}
	if h.halts != nil {
		for _, halt := range h.halts() {
			halts[halt.BlockchainID] = halt
		}
	}
	return halts
}

func (h *TreasuryBindingHandler) List(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	if _, err := principalFromRequest(r); err != nil {
		return err
	}
	if h.db == nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", nil)
	}
	var rows []struct {
		NetworkID       uuid.UUID  `gorm:"column:blockchain_id"`
		BoundAddress    string     `gorm:"column:main_address"`
		Revision        *int       `gorm:"column:revision"`
		PreviousAddress *string    `gorm:"column:previous_main_address"`
		Address         *string    `gorm:"column:address"`
		At              *time.Time `gorm:"column:created_at"`
		By              *string    `gorm:"column:created_by"`
		LeftBehind      *string    `gorm:"column:left_behind"`
	}
	if err := h.db.WithContext(r.Context()).Raw(`
		SELECT bound.blockchain_id, bound.main_address, latest.revision, latest.previous_main_address,
		       latest.main_address AS address, latest.created_at, latest.created_by, latest.left_behind::text AS left_behind
		  FROM chain_signer_bindings AS bound
		  LEFT JOIN LATERAL (
		      SELECT revision.revision, revision.previous_main_address, revision.main_address, revision.created_at,
		             revision.created_by, revision.left_behind
		        FROM chain_signer_binding_revisions AS revision
		       WHERE revision.blockchain_id = bound.blockchain_id
		       ORDER BY revision.revision DESC
		       LIMIT 1) AS latest ON TRUE
		 ORDER BY bound.blockchain_id`).Scan(&rows).Error; err != nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
	}
	halts := h.halted()
	response := treasuryBindingsResponse{Networks: make([]treasuryBinding, 0, len(rows))}
	for _, row := range rows {
		binding := treasuryBinding{NetworkID: row.NetworkID, State: bindingBound, BoundAddress: row.BoundAddress}
		if halt, ok := halts[row.NetworkID]; ok {
			derived := halt.Configured.MainAddress
			binding.State, binding.DerivedAddress = bindingHalted, &derived
			if derived == row.BoundAddress {
				binding.State = bindingPendingRestart
			}
		}
		if row.Revision != nil && row.PreviousAddress != nil && row.Address != nil && row.At != nil && row.By != nil &&
			row.LeftBehind != nil {
			rebind := &treasuryRebind{Revision: *row.Revision, PreviousAddress: *row.PreviousAddress,
				Address: *row.Address, At: row.At.UTC(), By: *row.By, LeftBehind: []ops.LeftBehind{}}
			if err := json.Unmarshal([]byte(*row.LeftBehind), &rebind.LeftBehind); err != nil {
				return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
			}
			binding.LastRebind = rebind
		}
		response.Networks = append(response.Networks, binding)
	}
	return writeJSON(w, http.StatusOK, response)
}

func (h *TreasuryBindingHandler) Rebind(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var payload rebindTreasuryRequest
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
	var halt *provisioning.TreasuryHalt
	if found, ok := h.halted()[id]; ok {
		halt = &found
	}
	rebound, err := ops.RebindTreasury(r.Context(), h.db, ops.RebindRequest{
		NetworkID: id, TypedSuffix: payload.TypedSuffix, Reason: payload.Reason,
		ConsoleAuditEventID: payload.ConsoleAuditEventID, Operator: "operator:" + principal.KeyID(),
	}, halt)
	var refusal *ops.RebindRefusal
	switch {
	case errors.As(err, &refusal):
		var body rebindConflict
		body.Error.Code, body.Error.Message = refusal.Code, refusal.Message
		body.RequestID = reqctx.RequestID(r.Context())
		return writeJSON(w, http.StatusConflict, body)
	case errors.Is(err, ops.ErrInvalidRebind):
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, err.Error(), err)
	case errors.Is(err, ops.ErrRebindNotFound):
		return apiError(http.StatusNotFound, errorCodeNotFound, "no such network", err)
	case err != nil:
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
	}
	return writeJSON(w, http.StatusOK, rebound)
}
