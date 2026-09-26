// Package sweeps is the testnet-only operator control of the sweep lanes; "open now" runs the lane's own tick.
package sweeps

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"

	"fiatless/internal/apiauth"
	"fiatless/internal/apperr"
	"fiatless/internal/evmsweep"
	"fiatless/internal/ops"
	"fiatless/internal/reqctx"
	"fiatless/internal/routes"
	"fiatless/pkg/utils"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type SessionOpener interface {
	QueueSessions(context.Context) error
}

// A network absent from openers has no lane; a session opened for it would never be planned.
type Handler struct {
	db      *gorm.DB
	openers map[uuid.UUID]SessionOpener
}

func NewHandler(db *gorm.DB, openers map[uuid.UUID]SessionOpener) *Handler {
	return &Handler{db: db, openers: openers}
}

func (h *Handler) Register(router *routes.Router) {
	router.Handle("POST /api/v1/sweeps/sessions", apperr.Wrap(h.OpenSession))
	router.Handle("GET /api/v1/sweeps/sessions", apperr.Wrap(h.ListSessions))
	router.Handle("GET /api/v1/sweeps/assets", apperr.Wrap(h.ListAssets))
	router.Handle("POST /api/v1/sweeps/assets/{chain_asset_id}", apperr.Wrap(h.SetAssetPolicy))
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

type casesResponse struct {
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
	return utils.RespondWithJSON(w, http.StatusOK, casesResponse{Cases: cases, Total: total})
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

type sessionsResponse struct {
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
	UpdatedAt          time.Time `gorm:"column:updated_at" json:"updated_at"`
}

type assetsResponse struct {
	NetworkID   uuid.UUID `json:"network_id"`
	LaneEnabled bool      `json:"lane_enabled"`
	Assets      []Asset   `json:"assets"`
}

type openSessionRequest struct {
	NetworkID uuid.UUID `json:"network_id"`
}

type setAssetPolicyRequest struct {
	SweepEnabled       *bool  `json:"sweep_enabled"`
	MinimumSweepAmount string `json:"minimum_sweep_amount"`
	RetainAmount       string `json:"retain_amount"`
	Reason             string `json:"reason"`
}

type assetPolicyResponse struct {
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

func (h *Handler) OpenSession(w http.ResponseWriter, r *http.Request) error {
	var payload *openSessionRequest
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
	if err := opener.QueueSessions(r.Context()); err != nil {
		return apperr.E(apperr.Internal, "could not run the sweep session tick", err)
	}
	open, err := h.sessions(r.Context(), payload.NetworkID, true)
	if err != nil {
		return err
	}
	if len(open) > 0 {
		return utils.RespondWithJSON(w, http.StatusOK, sessionsResponse{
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
	return utils.RespondWithJSON(w, http.StatusOK, sessionsResponse{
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
		       policy.retain_amount::text AS retain_amount
		  FROM chain_assets AS asset
		  JOIN coins AS coin ON coin.id = asset.coin_id
		  JOIN chain_asset_states AS state
		    ON state.chain_asset_id = asset.id
		   AND state.blockchain_id = asset.blockchain_id
		  LEFT JOIN chain_sweep_policies AS policy ON policy.chain_asset_id = asset.id
		 WHERE asset.blockchain_id = ?
		 ORDER BY (asset.standard <> 'native'), coin.symbol, asset.asset_key
	`, networkID).Scan(&assets)
	if result.Error != nil {
		return apperr.E(apperr.Internal, "could not list the network's assets", result.Error)
	}
	_, laneEnabled := h.openers[networkID]
	return utils.RespondWithJSON(w, http.StatusOK, assetsResponse{
		NetworkID: networkID, LaneEnabled: laneEnabled, Assets: assets,
	})
}

// The lane applies a new policy at its next start and a removal at its next tick.
func (h *Handler) SetAssetPolicy(w http.ResponseWriter, r *http.Request) error {
	chainAssetID, err := uuid.Parse(r.PathValue("chain_asset_id"))
	if err != nil {
		return apperr.E(apperr.Invalid, "invalid chain asset id", err)
	}
	var payload *setAssetPolicyRequest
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
	reason := strings.TrimSpace(payload.Reason)
	if reason == "" || len(reason) > 200 || strings.IndexFunc(reason, unicode.IsControl) != -1 {
		return apperr.E(apperr.Invalid, "reason must be 1 to 200 printable characters", nil)
	}
	principal, ok := apiauth.PrincipalFromContext(r.Context())
	if !ok {
		return apperr.E(apperr.Unauthorized, "unauthorized", nil)
	}
	if h == nil || h.db == nil {
		return apperr.E(apperr.Internal, "sweep control plane is unavailable", nil)
	}
	operator := "operator:" + principal.KeyID()

	if !*payload.SweepEnabled {
		auditID, err := ops.RemoveSweepPolicy(r.Context(), h.db, ops.RemoveSweepPolicyRequest{
			ChainAssetID: chainAssetID, Operator: operator, Reason: reason,
		})
		switch {
		case errors.Is(err, ops.ErrNoSweepPolicy):
			return refuse(w, r, reasonNoSweepPolicy, err.Error())
		case errors.Is(err, ops.ErrNativeSweepHasTokens):
			return refuse(w, r, reasonTokenPolicies, err.Error())
		case err != nil:
			return apperr.E(apperr.Internal, "could not remove the sweep policy", err)
		}
		return utils.RespondWithJSON(w, http.StatusOK, assetPolicyResponse{
			ChainAssetID: chainAssetID, AuditEventID: auditID,
		})
	}

	policy, err := ops.SetSweepPolicy(r.Context(), h.db, ops.SetSweepPolicyRequest{
		ChainAssetID: chainAssetID, MinimumSweepAmount: minimum, RetainAmount: retain,
		Operator: operator, Reason: reason,
	}, evmsweep.ValidateEnteredPolicy)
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
	return utils.RespondWithJSON(w, http.StatusOK, assetPolicyResponse{
		ChainAssetID: chainAssetID, SweepEnabled: true,
		MinimumSweepAmount: &policy.MinimumSweepAmount, RetainAmount: &policy.RetainAmount,
		AuditEventID: policy.AuditEventID,
	})
}

func refuse(w http.ResponseWriter, r *http.Request, reason, message string) error {
	return utils.RespondWithJSON(w, http.StatusConflict, map[string]string{
		"reason":     reason,
		"message":    message,
		"request_id": reqctx.RequestID(r.Context()),
	})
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

// openOnly is the uq_evm_sweep_sessions_active_asset predicate, the same one the lane's candidate query uses.
func (h *Handler) sessions(ctx context.Context, networkID uuid.UUID, openOnly bool) ([]Session, error) {
	sessions := make([]Session, 0)
	result := h.db.WithContext(ctx).Raw(`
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
	`, networkID, openOnly).Scan(&sessions)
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
			"the lane refused to open a session for network %s: its checkpoint is stale or "+
				"halted, its signer or runtime identity is not activated, or the lane's "+
				"policy does not name the asset; check chain_sync_checkpoints", networkID), nil
	}
}
