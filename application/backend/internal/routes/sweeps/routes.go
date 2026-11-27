// Package sweeps is the operator control of the sweep lanes, in both modes; "open now" runs the lane's own tick.
package sweeps

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"fiatless/internal/apiauth"
	"fiatless/internal/apperr"
	"fiatless/internal/ops"
	"fiatless/internal/routes"
	sweeprules "fiatless/internal/sweeps"
	"fiatless/pkg/utils"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Past the network's auto sweep switch: a person asked.
type SessionOpener interface {
	QueueSessionsNow(context.Context, uuid.UUID) error
}

// A network absent from openers has no lane; a session opened for it would never be planned. minimums: a lane's
// native minimum kept in its own setting instead of a policy row.
type Handler struct {
	db       *gorm.DB
	openers  map[uuid.UUID]SessionOpener
	minimums map[uuid.UUID]string
}

func NewHandler(db *gorm.DB, openers map[uuid.UUID]SessionOpener, minimums map[uuid.UUID]string) *Handler {
	return &Handler{db: db, openers: openers, minimums: minimums}
}

func (h *Handler) Register(router *routes.Router) {
	router.Handle("POST /api/v1/sweeps/sessions", apperr.Wrap(h.OpenSession))
	router.Handle("GET /api/v1/sweeps/sessions", apperr.Wrap(h.ListSessions))
	router.Handle("GET /api/v1/sweeps/assets", apperr.Wrap(h.ListAssets))
	router.Handle("POST /api/v1/sweeps/assets/{chain_asset_id}", apperr.Wrap(h.SetAssetPolicy))
	router.Handle("POST /api/v1/sweeps/networks/{network_id}", apperr.Wrap(h.SetNetworkSwitch))
	router.Handle("GET /api/v1/sweeps/cases", apperr.Wrap(h.ListCases))
}

// An EVM sweep case waiting for a person. No address or hash: the console shows this to every case reader.
type AttentionCase struct {
	ID          uuid.UUID `gorm:"column:id" json:"id"`
	NetworkID   uuid.UUID `gorm:"column:blockchain_id" json:"network_id"`
	ChainName   string    `gorm:"column:chain_name" json:"chain_name"`
	Network     *string   `gorm:"column:network" json:"network"`
	LegID       uuid.UUID `gorm:"column:leg_id" json:"leg_id"`
	LegKind     string    `gorm:"column:leg_kind" json:"leg_kind"`
	Symbol      string    `gorm:"column:symbol" json:"symbol"`
	Reason      string    `gorm:"column:reason" json:"reason"`
	LastCode    *string   `gorm:"column:last_code" json:"last_code"`
	RequestedAt time.Time `gorm:"column:attention_requested_at" json:"attention_requested_at"`
	AgeSeconds  int64     `gorm:"column:age_seconds" json:"age_seconds"`
	Total       int64     `gorm:"column:total" json:"-"`
}

type CasesResponse struct {
	Cases []AttentionCase `json:"cases"`
	Total int64           `json:"total"`
}

// Oldest first; the age is the database's clock.
func (h *Handler) ListCases(w http.ResponseWriter, r *http.Request) error {
	if h == nil || h.db == nil {
		return apperr.E(apperr.Internal, "sweep control plane is unavailable", nil)
	}
	cases := make([]AttentionCase, 0)
	result := h.db.WithContext(r.Context()).Raw(`
		SELECT reconciliation.id, reconciliation.blockchain_id, chain.name AS chain_name, chain.network,
		       leg.id AS leg_id, leg.kind AS leg_kind, coin.symbol,
		       reconciliation.attention_reason_code AS reason,
		       reconciliation.last_safe_error_code AS last_code,
		       reconciliation.attention_requested_at,
		       floor(extract(epoch FROM clock_timestamp() - reconciliation.attention_requested_at))::bigint
		           AS age_seconds,
		       count(*) OVER () AS total
		  FROM evm_sweep_reconciliation_cases AS reconciliation
		  JOIN evm_sweep_leg_executions AS leg ON leg.id = reconciliation.evm_sweep_leg_execution_id
		  JOIN blockchains AS chain ON chain.id = reconciliation.blockchain_id
		  JOIN chain_assets AS asset ON asset.id = leg.chain_asset_id
		  JOIN coins AS coin ON coin.id = asset.coin_id
		 WHERE reconciliation.status = 'operator_attention'
		 ORDER BY reconciliation.attention_requested_at, reconciliation.id
		 LIMIT 100
	`).Scan(&cases)
	if result.Error != nil {
		return apperr.E(apperr.Internal, "could not list the sweep cases", result.Error)
	}
	var total int64
	if len(cases) > 0 {
		total = cases[0].Total
	}
	return utils.RespondWithJSON(w, http.StatusOK, CasesResponse{Cases: cases, Total: total})
}

type Session struct {
	ID            uuid.UUID  `gorm:"column:id" json:"id"`
	NetworkID     uuid.UUID  `gorm:"column:blockchain_id" json:"network_id"`
	ChainAssetID  uuid.UUID  `gorm:"column:chain_asset_id" json:"chain_asset_id"`
	AssetKey      string     `gorm:"column:asset_key" json:"asset_key"`
	Standard      string     `gorm:"column:standard" json:"standard"`
	State         string     `gorm:"column:status" json:"state"`
	FailureCode   *string    `gorm:"column:failure_code" json:"failure_code"`
	CreatedBy     string     `gorm:"column:created_by" json:"created_by"`
	OpenedAt      time.Time  `gorm:"column:created_at" json:"opened_at"`
	CompletedAt   *time.Time `gorm:"column:completed_at" json:"completed_at"`
	ItemsTotal    int64      `gorm:"column:items_total" json:"items_total"`
	ItemsQueued   int64      `gorm:"column:items_queued" json:"items_queued"`
	ItemsReserved int64      `gorm:"column:items_reserved" json:"items_reserved"`
	ItemsSettled  int64      `gorm:"column:items_settled" json:"items_settled"`
	ItemsSkipped  int64      `gorm:"column:items_skipped" json:"items_skipped"`
}

type SessionsResponse struct {
	NetworkID uuid.UUID `json:"network_id"`
	Sessions  []Session `json:"sessions"`
}

type Asset struct {
	ID                 uuid.UUID `gorm:"column:id" json:"id"`
	AssetKey           string    `gorm:"column:asset_key" json:"asset_key"`
	Standard           string    `gorm:"column:standard" json:"standard"`
	Symbol             string    `gorm:"column:symbol" json:"symbol"`
	Name               string    `gorm:"column:name" json:"name"`
	State              string    `gorm:"column:state" json:"state"`
	SweepEnabled       bool      `gorm:"column:sweep_enabled" json:"sweep_enabled"`
	MinimumSweepAmount *string   `gorm:"column:minimum_sweep_amount" json:"minimum_sweep_amount"`
	RetainAmount       *string   `gorm:"column:retain_amount" json:"retain_amount"`
	// "set" by a person, "default" by the network, null with no minimum.
	Source *string `gorm:"column:source" json:"source"`
	// A person stopped its sweeping: the network's default leaves it alone.
	Declined  bool      `gorm:"column:declined" json:"declined"`
	UpdatedAt time.Time `gorm:"column:updated_at" json:"updated_at"`
}

type AssetsResponse struct {
	NetworkID   uuid.UUID `json:"network_id"`
	LaneEnabled bool      `json:"lane_enabled"`
	AutoSweep   bool      `json:"auto_sweep"`
	// Auto sweep's pace; null opens a pass on every tick of the lane.
	IntervalMinutes *int64     `json:"interval_minutes"`
	OpensNow        bool       `json:"opens_now"`
	LastSweepAt     *time.Time `json:"last_sweep_at"`
	Assets          []Asset    `json:"assets"`
}

type OpenSessionRequest struct {
	NetworkID uuid.UUID `json:"network_id"`
}

type SetAssetPolicyRequest struct {
	SweepEnabled       *bool  `json:"sweep_enabled"`
	MinimumSweepAmount string `json:"minimum_sweep_amount"`
	RetainAmount       string `json:"retain_amount"`
	Reason             string `json:"reason"`
}

type AssetPolicyResponse struct {
	ChainAssetID       uuid.UUID `json:"chain_asset_id"`
	SweepEnabled       bool      `json:"sweep_enabled"`
	MinimumSweepAmount *string   `json:"minimum_sweep_amount"`
	RetainAmount       *string   `json:"retain_amount"`
	AuditEventID       uuid.UUID `json:"audit_event_id"`
}

const (
	reasonLaneDisabled      = "lane_disabled"
	reasonNoSweepableAssets = "no_sweepable_assets"
	reasonNoDepositWallets  = "no_deposit_wallets"
	reasonHistoryIncomplete = "history_incomplete"
	reasonPolicyNotReady    = "policy_not_ready"
	reasonAssetNotActive    = "asset_not_active"
	reasonNativePolicyFirst = "native_policy_required"
	reasonTokenPolicies     = "token_policies_remain"
	reasonNoSweepPolicy     = "no_sweep_policy"
)

// One change a call: the switch, or the interval (0 clears it).
type SetNetworkSwitchRequest struct {
	Enabled         *bool  `json:"enabled"`
	IntervalMinutes *int64 `json:"interval_minutes"`
	Reason          string `json:"reason"`
}

type NetworkSwitchResponse struct {
	NetworkID       uuid.UUID   `json:"network_id"`
	AutoSweep       bool        `json:"auto_sweep"`
	IntervalMinutes *int64      `json:"interval_minutes"`
	NeedsMinimum    []uuid.UUID `json:"needs_minimum"`
	AuditEventID    uuid.UUID   `json:"audit_event_id"`
}

func (h *Handler) OpenSession(w http.ResponseWriter, r *http.Request) error {
	var payload *OpenSessionRequest
	if err := routes.DecodeJSON(r, &payload); err != nil {
		return err
	}
	if payload == nil || payload.NetworkID == uuid.Nil {
		return apperr.E(apperr.Invalid, "network_id is required", nil)
	}
	if err := h.requireNetwork(r.Context(), payload.NetworkID); err != nil {
		return err
	}
	opener, ok := h.openers[payload.NetworkID]
	if !ok {
		return refuse(w, r, reasonLaneDisabled,
			"no consolidation lane for this network is enabled in this process; "+
				"a session opened here would never be planned")
	}
	if err := opener.QueueSessionsNow(r.Context(), payload.NetworkID); err != nil {
		return apperr.E(apperr.Internal, "could not run the sweep session tick", err)
	}
	open, err := h.sessions(r.Context(), payload.NetworkID, true)
	if err != nil {
		return err
	}
	if len(open) > 0 {
		return utils.RespondWithJSON(w, http.StatusOK, SessionsResponse{
			NetworkID: payload.NetworkID, Sessions: open,
		})
	}
	reason, message, err := h.diagnose(r.Context(), payload.NetworkID)
	if err != nil {
		return err
	}
	return refuse(w, r, reason, message)
}

func (h *Handler) ListSessions(w http.ResponseWriter, r *http.Request) error {
	networkID, err := networkQuery(r)
	if err != nil {
		return err
	}
	if err := h.requireNetwork(r.Context(), networkID); err != nil {
		return err
	}
	sessions, err := h.sessions(r.Context(), networkID, false)
	if err != nil {
		return err
	}
	return utils.RespondWithJSON(w, http.StatusOK, SessionsResponse{
		NetworkID: networkID, Sessions: sessions,
	})
}

func (h *Handler) ListAssets(w http.ResponseWriter, r *http.Request) error {
	networkID, err := networkQuery(r)
	if err != nil {
		return err
	}
	if err := h.requireNetwork(r.Context(), networkID); err != nil {
		return err
	}
	assets := make([]Asset, 0)
	result := h.db.WithContext(r.Context()).Raw(`
		SELECT asset.id, asset.asset_key, asset.standard, coin.symbol, coin.name,
		       state.state, state.sweep_enabled, state.updated_at,
		       policy.minimum_sweep_amount::text AS minimum_sweep_amount,
		       policy.retain_amount::text AS retain_amount,
		       CASE WHEN policy.created_by = ? THEN 'default' WHEN policy.created_by IS NOT NULL THEN 'set' END
		           AS source,
		       EXISTS (SELECT 1 FROM chain_sweep_declines AS decline WHERE decline.chain_asset_id = asset.id)
		           AS declined
		  FROM chain_assets AS asset
		  JOIN coins AS coin ON coin.id = asset.coin_id
		  JOIN chain_asset_states AS state
		    ON state.chain_asset_id = asset.id
		   AND state.blockchain_id = asset.blockchain_id
		  LEFT JOIN chain_sweep_policies AS policy ON policy.chain_asset_id = asset.id
		 WHERE asset.blockchain_id = ?
		 ORDER BY (asset.standard <> 'native'), coin.symbol, asset.asset_key
	`, ops.AutoSweepOperator, networkID).Scan(&assets)
	if result.Error != nil {
		return apperr.E(apperr.Internal, "could not list the network's assets", result.Error)
	}
	// A lane that keeps its own native minimum shows it where a policy would be.
	if minimum, kept := h.minimums[networkID]; kept {
		for index := range assets {
			if assets[index].Standard == "native" && assets[index].MinimumSweepAmount == nil {
				retain, source := "0", "default"
				assets[index].MinimumSweepAmount, assets[index].RetainAmount = &minimum, &retain
				assets[index].Source = &source
			}
		}
	}
	// The newest settled item, by idx_evm_sweep_items_settled, or confirmed run: a network runs one at a time.
	var state struct {
		AutoSweep       bool       `gorm:"column:auto_sweep"`
		IntervalMinutes *int64     `gorm:"column:interval_minutes"`
		LastSweepAt     *time.Time `gorm:"column:last_sweep_at"`
	}
	if err := h.db.WithContext(r.Context()).Raw(`
		SELECT NOT EXISTS (
		           SELECT 1 FROM chain_sweep_switches WHERE blockchain_id = ? AND NOT enabled) AS auto_sweep,
		       (SELECT interval_minutes FROM chain_sweep_switches WHERE blockchain_id = ?) AS interval_minutes,
		       GREATEST(
		           (SELECT item.updated_at FROM evm_sweep_items AS item
		             WHERE item.blockchain_id = ? AND item.status = 'settled'
		             ORDER BY item.updated_at DESC LIMIT 1),
		           (SELECT run.updated_at FROM bitcoin_sweep_runs AS run
		             WHERE run.blockchain_id = ? AND run.status = 'confirmed'
		             ORDER BY run.updated_at DESC LIMIT 1)) AS last_sweep_at
	`, networkID, networkID, networkID, networkID).Scan(&state).Error; err != nil {
		return apperr.E(apperr.Internal, "could not read the network's sweeping", err)
	}
	_, laneEnabled := h.openers[networkID]
	return utils.RespondWithJSON(w, http.StatusOK, AssetsResponse{
		NetworkID: networkID, LaneEnabled: laneEnabled, AutoSweep: state.AutoSweep,
		IntervalMinutes: state.IntervalMinutes, OpensNow: laneEnabled, LastSweepAt: state.LastSweepAt, Assets: assets,
	})
}

// Off keeps every policy and stops only new sessions; on writes the network's defaults. Both apply at the next tick.
func (h *Handler) SetNetworkSwitch(w http.ResponseWriter, r *http.Request) error {
	networkID, err := uuid.Parse(r.PathValue("network_id"))
	if err != nil || networkID == uuid.Nil {
		return apperr.E(apperr.Invalid, "invalid network id", err)
	}
	var payload *SetNetworkSwitchRequest
	if err := routes.DecodeJSON(r, &payload); err != nil {
		return err
	}
	if payload == nil || (payload.Enabled == nil) == (payload.IntervalMinutes == nil) {
		return apperr.E(apperr.Invalid, "send enabled or interval_minutes, one of them", nil)
	}
	principal, ok := apiauth.PrincipalFromContext(r.Context())
	if !ok {
		return apperr.E(apperr.Unauthorized, "unauthorized", nil)
	}
	if h == nil || h.db == nil {
		return apperr.E(apperr.Internal, "sweep control plane is unavailable", nil)
	}
	operator := "operator:" + principal.KeyID()
	var switched ops.SweepSwitch
	if payload.IntervalMinutes != nil {
		switched, err = ops.SetSweepInterval(r.Context(), h.db, ops.SetSweepIntervalRequest{
			NetworkID: networkID, Minutes: *payload.IntervalMinutes, Operator: operator, Reason: payload.Reason,
		})
	} else {
		switched, err = ops.SetSweepSwitch(r.Context(), h.db, ops.SetSweepSwitchRequest{
			NetworkID: networkID, Enabled: *payload.Enabled, Operator: operator, Reason: payload.Reason,
		}, sweeprules.DefaultSweepPolicy, sweeprules.ValidateEnteredPolicy)
		if err == nil {
			switched.IntervalMinutes, err = h.interval(r.Context(), networkID)
		}
	}
	switch {
	case errors.Is(err, ops.ErrSweepNetworkNotFound):
		return apperr.E(apperr.NotFound, "network not found", err)
	case errors.Is(err, ops.ErrInvalidSweepPolicy):
		return apperr.E(apperr.Invalid, err.Error(), nil)
	case err != nil:
		return apperr.E(apperr.Internal, "could not switch the network's auto sweep", err)
	}
	needs := switched.NeedsMinimum
	if needs == nil {
		needs = []uuid.UUID{}
	}
	return utils.RespondWithJSON(w, http.StatusOK, NetworkSwitchResponse{
		NetworkID: networkID, AutoSweep: switched.Enabled, IntervalMinutes: switched.IntervalMinutes,
		NeedsMinimum: needs, AuditEventID: switched.AuditEventID,
	})
}

func (h *Handler) interval(ctx context.Context, networkID uuid.UUID) (*int64, error) {
	var rows []struct {
		IntervalMinutes *int64 `gorm:"column:interval_minutes"`
	}
	if err := h.db.WithContext(ctx).Raw(`SELECT interval_minutes FROM chain_sweep_switches WHERE blockchain_id = ?`,
		networkID).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read the network's auto sweep interval: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return rows[0].IntervalMinutes, nil
}

// A set, changed or removed policy applies at the lane's next tick.
func (h *Handler) SetAssetPolicy(w http.ResponseWriter, r *http.Request) error {
	chainAssetID, err := uuid.Parse(r.PathValue("chain_asset_id"))
	if err != nil {
		return apperr.E(apperr.Invalid, "invalid chain asset id", err)
	}
	var payload *SetAssetPolicyRequest
	if err := routes.DecodeJSON(r, &payload); err != nil {
		return err
	}
	if payload == nil || payload.SweepEnabled == nil {
		return apperr.E(apperr.Invalid, "sweep_enabled is required", nil)
	}
	minimum := strings.TrimSpace(payload.MinimumSweepAmount)
	retain := strings.TrimSpace(payload.RetainAmount)
	if *payload.SweepEnabled && minimum == "" {
		return apperr.E(apperr.Invalid, "minimum_sweep_amount is required to sweep", nil)
	}
	if !*payload.SweepEnabled && (minimum != "" || retain != "") {
		return apperr.E(apperr.Invalid, "amounts are accepted only with sweep_enabled true", nil)
	}
	if retain == "" {
		retain = "0"
	}
	principal, ok := apiauth.PrincipalFromContext(r.Context())
	if !ok {
		return apperr.E(apperr.Unauthorized, "unauthorized", nil)
	}
	if h == nil || h.db == nil {
		return apperr.E(apperr.Internal, "sweep control plane is unavailable", nil)
	}
	operator := "operator:" + principal.KeyID()

	// ops checks the reason, for the terminal's door too.
	if !*payload.SweepEnabled {
		auditID, err := ops.RemoveSweepPolicy(r.Context(), h.db, ops.RemoveSweepPolicyRequest{
			ChainAssetID: chainAssetID, Operator: operator, Reason: payload.Reason,
		})
		switch {
		case errors.Is(err, ops.ErrNoSweepPolicy):
			return refuse(w, r, reasonNoSweepPolicy, err.Error())
		case errors.Is(err, ops.ErrNativeSweepHasTokens):
			return refuse(w, r, reasonTokenPolicies, err.Error())
		case errors.Is(err, ops.ErrInvalidSweepPolicy):
			return apperr.E(apperr.Invalid, err.Error(), nil)
		case err != nil:
			return apperr.E(apperr.Internal, "could not remove the sweep policy", err)
		}
		return utils.RespondWithJSON(w, http.StatusOK, AssetPolicyResponse{
			ChainAssetID: chainAssetID, AuditEventID: auditID,
		})
	}

	policy, err := ops.SetSweepPolicy(r.Context(), h.db, ops.SetSweepPolicyRequest{
		ChainAssetID: chainAssetID, MinimumSweepAmount: minimum, RetainAmount: retain,
		Operator: operator, Reason: payload.Reason,
	}, sweeprules.ValidateEnteredPolicy)
	switch {
	case errors.Is(err, ops.ErrAssetNotAdmitted):
		return apperr.E(apperr.NotFound, "asset not found", err)
	case errors.Is(err, ops.ErrAssetNotActive):
		return refuse(w, r, reasonAssetNotActive, err.Error())
	case errors.Is(err, ops.ErrTokenSweepNeedsNative):
		return refuse(w, r, reasonNativePolicyFirst, err.Error())
	case errors.Is(err, ops.ErrInvalidSweepPolicy):
		return apperr.E(apperr.Invalid, err.Error(), nil)
	case err != nil:
		return apperr.E(apperr.Internal, "could not set the sweep policy", err)
	}
	return utils.RespondWithJSON(w, http.StatusOK, AssetPolicyResponse{
		ChainAssetID: chainAssetID, SweepEnabled: true,
		MinimumSweepAmount: &policy.MinimumSweepAmount, RetainAmount: &policy.RetainAmount,
		AuditEventID: policy.AuditEventID,
	})
}

// A refusal's reason is its error.code.
func refuse(w http.ResponseWriter, r *http.Request, reason, message string) error {
	apperr.WriteError(w, r, http.StatusConflict, apperr.Detail{Code: reason, Message: message})
	return nil
}

func networkQuery(r *http.Request) (uuid.UUID, error) {
	networkID, err := uuid.Parse(r.URL.Query().Get("network_id"))
	if err != nil || networkID == uuid.Nil {
		return uuid.Nil, apperr.E(apperr.Invalid, "network_id must be a uuid", err)
	}
	return networkID, nil
}

func (h *Handler) requireNetwork(ctx context.Context, networkID uuid.UUID) error {
	if h == nil || h.db == nil {
		return apperr.E(apperr.Internal, "sweep control plane is unavailable", nil)
	}
	var count int64
	if err := h.db.WithContext(ctx).Raw(
		`SELECT count(*) FROM blockchains WHERE id = ?`, networkID,
	).Scan(&count).Error; err != nil {
		return apperr.E(apperr.Internal, "could not read the network", err)
	}
	if count != 1 {
		return apperr.E(apperr.NotFound, "network not found", nil)
	}
	return nil
}

// openOnly: every session the lane still plans or drains; a following one drains beside an earlier one of its asset.
// A consolidation run is one session of one item, the transaction gathering the network's deposit coins.
func (h *Handler) sessions(ctx context.Context, networkID uuid.UUID, openOnly bool) ([]Session, error) {
	sessions := make([]Session, 0)
	result := h.db.WithContext(ctx).Raw(`
		SELECT * FROM ((
		SELECT session.id, session.blockchain_id, session.chain_asset_id,
		       asset.asset_key, asset.standard, session.status, session.failure_code,
		       session.created_by, session.created_at, session.completed_at,
		       count(item.id) AS items_total,
		       count(item.id) FILTER (WHERE item.status = 'queued') AS items_queued,
		       count(item.id) FILTER (WHERE item.status = 'reserved') AS items_reserved,
		       count(item.id) FILTER (WHERE item.status = 'settled') AS items_settled,
		       count(item.id) FILTER (WHERE item.status = 'skipped') AS items_skipped
		  FROM evm_sweep_sessions AS session
		  JOIN chain_assets AS asset ON asset.id = session.chain_asset_id
		  LEFT JOIN evm_sweep_items AS item ON item.session_id = session.id
		 WHERE session.blockchain_id = ?
		   AND (NOT ? OR (
		       session.status IN ('queued','planning','planned')
		       AND session.completed_at IS NULL
		   ))
		 GROUP BY session.id, asset.asset_key, asset.standard
		 ORDER BY session.created_at DESC, session.id DESC
		 LIMIT 50
		) UNION ALL (
		SELECT run.id, run.blockchain_id, run.chain_asset_id, asset.asset_key, asset.standard, run.status,
		       run.failure_code, run.created_by, run.created_at,
		       CASE WHEN run.status IN ('confirmed', 'failed') THEN run.updated_at END,
		       1, (run.status = 'queued')::int, (run.status IN ('signing', 'broadcast'))::int,
		       (run.status = 'confirmed')::int, (run.status = 'failed')::int
		  FROM bitcoin_sweep_runs AS run
		  JOIN chain_assets AS asset ON asset.id = run.chain_asset_id
		 WHERE run.blockchain_id = ?
		   AND (NOT ? OR run.status IN ('queued', 'signing', 'broadcast'))
		 ORDER BY run.created_at DESC, run.id DESC
		 LIMIT 50
		)) AS listed
		 ORDER BY listed.created_at DESC, listed.id DESC
		 LIMIT 50
	`, networkID, openOnly, networkID, openOnly).Scan(&sessions)
	if result.Error != nil {
		return nil, apperr.E(apperr.Internal, "could not list sweep sessions", result.Error)
	}
	return sessions, nil
}

// Mirrors evmsweep.sweepSessionCandidates' order: gate, active wallet, history sync, then QueueSession's refusal.
func (h *Handler) diagnose(ctx context.Context, networkID uuid.UUID) (string, string, error) {
	var found struct {
		SweepableAssets bool `gorm:"column:sweepable_assets"`
		ActiveWallets   bool `gorm:"column:active_wallets"`
		SyncedWallets   bool `gorm:"column:synced_wallets"`
	}
	result := h.db.WithContext(ctx).Raw(`
		SELECT EXISTS (
		           SELECT 1 FROM chain_asset_states AS state
		            WHERE state.blockchain_id = ?
		              AND state.state = 'active' AND state.sweep_enabled
		       ) AS sweepable_assets,
		       EXISTS (
		           SELECT 1 FROM deposit_wallets AS deposit
		            WHERE deposit.blockchain_id = ? AND deposit.status = 'active'
		       ) AS active_wallets,
		       EXISTS (
		           SELECT 1 FROM deposit_wallets AS deposit
		            WHERE deposit.blockchain_id = ? AND deposit.status = 'active'
		              AND deposit.history_sync_status = 'completed'
		       ) AS synced_wallets
	`, networkID, networkID, networkID).Scan(&found)
	if result.Error != nil {
		return "", "", apperr.E(apperr.Internal, "could not diagnose the network", result.Error)
	}
	switch {
	case !found.SweepableAssets:
		return reasonNoSweepableAssets,
			"no active asset on this network has a sweep policy; set one first", nil
	case !found.ActiveWallets:
		return reasonNoDepositWallets,
			"no active deposit wallet exists on this network; nothing to sweep", nil
	case !found.SyncedWallets:
		return reasonHistoryIncomplete,
			"no active deposit wallet on this network has completed history sync; " +
				"a balance is only trusted once its history is complete", nil
	default:
		return reasonPolicyNotReady, fmt.Sprintf(
			"the lane opened nothing for network %s: no deposit address holds coins to gather yet, its "+
				"checkpoint is stale or halted, its signer or runtime identity is not activated, or the lane's "+
				"policy does not name the asset; check chain_sync_checkpoints", networkID), nil
	}
}
