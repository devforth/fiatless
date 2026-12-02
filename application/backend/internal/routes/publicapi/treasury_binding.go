package publicapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/ops"
	"fiatless/internal/reqctx"
	"fiatless/internal/routes"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Each network's treasury binding against the seed this process holds, and the door that starts a halted one over.
type TreasuryBindingHandler struct {
	db    *gorm.DB
	halts func() []provisioning.TreasuryHalt
	// Networks this process started over: the scanner it composed before reads them again only after a restart.
	startedOver sync.Map
}

func NewTreasuryBindingHandler(db *gorm.DB, halts func() []provisioning.TreasuryHalt) *TreasuryBindingHandler {
	return &TreasuryBindingHandler{db: db, halts: halts}
}

func (h *TreasuryBindingHandler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/admin/treasury-bindings", adaptError(h.List))
	router.Handle("POST /api/v1/admin/treasury-bindings/{id}/start-over", adaptError(h.StartOver))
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

// What starting a halted network over removes, and the amounts only the old seed can move afterwards.
type startOverPreview struct {
	// seed_changed: this seed derives another treasury; chain_reset: the node lost the chain the network was read on.
	Reason            string `json:"reason"`
	NetworkName       string `json:"network_name"`
	CustomerAddresses int64  `json:"customer_addresses"`
	Payments          int64  `json:"payments"`
	Payouts           int64  `json:"payouts"`
	Sweeps            int64  `json:"sweeps"`
	// Payouts and sweeps not finished: the door refuses while there is one.
	InFlight int64            `json:"in_flight"`
	Assets   []startOverAsset `json:"assets"`
}

type startOverAsset struct {
	ChainAssetID        uuid.UUID `json:"chain_asset_id"`
	Symbol              string    `json:"symbol"`
	Ledger              string    `json:"ledger"`
	AtTreasury          string    `json:"at_treasury"`
	AtCustomerAddresses string    `json:"at_customer_addresses"`
}

type treasuryBinding struct {
	NetworkID uuid.UUID `json:"network_id"`
	// bound: this seed derives it; halted: it derives derived_address instead; restart_pending: started over, and
	// the network runs again once the api restarts.
	State          string            `json:"state"`
	BoundAddress   string            `json:"bound_address"`
	DerivedAddress *string           `json:"derived_address"`
	LastRebind     *treasuryRebind   `json:"last_rebind"`
	StartOver      *startOverPreview `json:"start_over"`
	// The bound treasury had activity on chain before Fiatless bound it: a warning, never a halt.
	TreasuryUsedBefore bool `json:"treasury_used_before"`
}

type treasuryBindingsResponse struct {
	Networks []treasuryBinding `json:"networks"`
}

type startOverRequest struct {
	TypedName           string    `json:"typed_name"`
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
		UsedBefore      bool       `gorm:"column:used_before"`
		ChainReset      bool       `gorm:"column:chain_reset"`
	}
	if err := h.db.WithContext(r.Context()).Raw(`
		SELECT bound.blockchain_id, bound.main_address, latest.revision, latest.previous_main_address,
		       latest.main_address AS address, latest.created_at, latest.created_by, latest.left_behind::text AS left_behind,
		       COALESCE(fresh.used_before, false) AS used_before,
		       EXISTS (SELECT 1 FROM chain_sync_checkpoints AS checkpoint
		                WHERE checkpoint.blockchain_id = bound.blockchain_id AND checkpoint.halt_reason = ?) AS chain_reset
		  FROM chain_signer_bindings AS bound
		  LEFT JOIN treasury_freshness AS fresh
		    ON fresh.blockchain_id = bound.blockchain_id AND fresh.main_address = bound.main_address
		  LEFT JOIN LATERAL (
		      SELECT revision.revision, revision.previous_main_address, revision.main_address, revision.created_at,
		             revision.created_by, revision.left_behind
		        FROM chain_signer_binding_revisions AS revision
		       WHERE revision.blockchain_id = bound.blockchain_id
		       ORDER BY revision.revision DESC
		       LIMIT 1) AS latest ON TRUE
		 ORDER BY bound.blockchain_id`, scan.NodeHeadBelowCheckpoint).Scan(&rows).Error; err != nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
	}
	halts := h.halted()
	response := treasuryBindingsResponse{Networks: make([]treasuryBinding, 0, len(rows))}
	for _, row := range rows {
		binding := treasuryBinding{NetworkID: row.NetworkID, State: bindingBound, BoundAddress: row.BoundAddress,
			TreasuryUsedBefore: row.UsedBefore}
		if halt, ok := halts[row.NetworkID]; ok {
			derived := halt.Configured.MainAddress
			binding.State, binding.DerivedAddress = bindingHalted, &derived
			if derived == row.BoundAddress {
				binding.State = bindingPendingRestart
			}
		}
		if _, ok := h.startedOver.Load(row.NetworkID); ok {
			binding.State = bindingPendingRestart
		}
		// A reset test network is bound as it was; its node no longer has the chain it was read on.
		if reason := startOverReason(binding.State, row.ChainReset); reason != "" {
			preview, err := h.startOverPreview(r, row.NetworkID)
			if err != nil {
				return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
			}
			preview.Reason = reason
			binding.StartOver = &preview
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

func startOverReason(state string, chainReset bool) string {
	switch {
	case state == bindingHalted:
		return ops.StartOverSeedChanged
	case chainReset:
		return ops.StartOverChainReset
	}
	return ""
}

// Read for a halted network only: a binding that holds needs none.
func (h *TreasuryBindingHandler) startOverPreview(r *http.Request, network uuid.UUID) (startOverPreview, error) {
	db := h.db.WithContext(r.Context())
	var counts struct {
		NetworkName                                            string
		CustomerAddresses, Payments, Payouts, Sweeps, InFlight int64
	}
	if err := db.Raw(`
		SELECT network.name AS network_name,
		       (SELECT count(*) FROM deposit_wallets WHERE blockchain_id = network.id) AS customer_addresses,
		       (SELECT count(*) FROM wallet_movements AS movement
		          JOIN deposit_wallets AS deposit ON deposit.wallet_id = movement.wallet_id
		         WHERE deposit.blockchain_id = network.id AND movement.amount > 0) AS payments,
		       (SELECT count(*) FROM withdrawals WHERE blockchain_id = network.id AND kind = 'payout') AS payouts,
		       (SELECT count(*) FROM withdrawals WHERE blockchain_id = network.id AND kind <> 'payout')
		         + (SELECT count(*) FROM bitcoin_sweep_runs WHERE blockchain_id = network.id) AS sweeps,
		       (SELECT count(*) FROM withdrawals
		         WHERE blockchain_id = network.id AND status NOT IN ('confirmed', 'failed'))
		         + (SELECT count(*) FROM bitcoin_sweep_runs
		             WHERE blockchain_id = network.id AND status NOT IN ('confirmed', 'failed')) AS in_flight
		  FROM blockchains AS network WHERE network.id = ?`, network).Scan(&counts).Error; err != nil {
		return startOverPreview{}, err
	}
	preview := startOverPreview{NetworkName: counts.NetworkName, CustomerAddresses: counts.CustomerAddresses,
		Payments: counts.Payments, Payouts: counts.Payouts, Sweeps: counts.Sweeps, InFlight: counts.InFlight,
		Assets: []startOverAsset{}}
	var assets []startOverAsset
	if err := db.Raw(`
		SELECT asset.id AS chain_asset_id, COALESCE(coin.symbol, asset.asset_key) AS symbol, amounts.ledger,
		       amounts.at_treasury, amounts.at_customer_addresses
		  FROM chain_assets AS asset
		  LEFT JOIN coins AS coin ON coin.id = asset.coin_id
		 CROSS JOIN LATERAL (
		       SELECT COALESCE((SELECT trim_scale(sum(balance.posted))::text
		                          FROM project_asset_accounts AS account
		                          JOIN project_asset_account_balances AS balance
		                            ON balance.project_asset_account_id = account.id
		                         WHERE account.chain_asset_id = asset.id), '0') AS ledger,
		              COALESCE((SELECT trim_scale(custody.treasury_balance)::text FROM treasury_custody AS custody
		                         WHERE custody.chain_asset_id = asset.id), '0') AS at_treasury,
		              COALESCE((SELECT trim_scale(sum(reading.balance))::text FROM deposit_balance_readings AS reading
		                         WHERE reading.chain_asset_id = asset.id), '0') AS at_customer_addresses) AS amounts
		 WHERE asset.blockchain_id = ?
		   AND (amounts.ledger, amounts.at_treasury, amounts.at_customer_addresses) <> ('0', '0', '0')
		 ORDER BY asset.id`, network).Scan(&assets).Error; err != nil {
		return startOverPreview{}, err
	}
	preview.Assets = append(preview.Assets, assets...)
	return preview, nil
}

func (h *TreasuryBindingHandler) StartOver(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var payload startOverRequest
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
	started, err := ops.StartNetworkOver(r.Context(), h.db, ops.RebindRequest{
		NetworkID: id, TypedName: payload.TypedName, Reason: payload.Reason,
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
	h.startedOver.Store(id, struct{}{})
	return writeJSON(w, http.StatusOK, started)
}
