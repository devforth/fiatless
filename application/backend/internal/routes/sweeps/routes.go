// Package sweeps is the operator's hand on the consolidation lanes: open a
// network's sweep session now instead of at the next poll, set or remove one
// asset's sweep policy, and read the sessions back. It adds no second way to open a session:
// "now" is the lane's own session tick, run for the operator, with every gate
// the tick applies. Testnet only, like the other console control-plane routes
// (server/router.go): sweep control stays off the merchant contract because
// sweeping is an internal treasury operation with operator tooling, not a
// customer API, and the parity test refuses any "sweep" path on the mainnet
// router.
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

// SessionOpener is one lane's session tick (chains.SweepSessionOpener): the
// method the scheduler runs every poll interval.
type SessionOpener interface {
	QueueSessions(context.Context) error
}

// Handler serves the sweep control plane. openers maps every network with a
// running consolidation lane in this process to that lane's tick; a network
// absent from it has no lane, and a session opened for it would never be
// planned.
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
}

// Session is one evm_sweep_sessions row as the console reads it; the item
// counts are what the lane has done with it so far.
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

// Asset is one of a network's assets with its sweep capability and policy.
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

// The 409 reasons an operator can act on.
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

// OpenSession runs the network's lane tick now and answers with every session
// open for the network afterwards: the one it just opened, or the one that was
// already open, never a second one for the same asset
// (uq_evm_sweep_sessions_active_asset). When nothing is open it says why.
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

// ListSessions answers the network's most recent sessions, open or not.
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

// ListAssets answers the network's assets with each one's sweep policy and
// whether this process runs a lane that would read it.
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

// SetAssetPolicy sets one asset's sweep policy (sweep_enabled true) or removes
// it (false); the lane applies a new policy at its next start and a removal at
// its next tick.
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
	// The API key identity: the console names the human in its own audit row.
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

// refuse is the 409 the console shows verbatim: a stable reason code and the
// sentence that says what to do about it.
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

// sessions reads a network's sessions newest first; openOnly narrows it to the
// sessions uq_evm_sweep_sessions_active_asset counts as live, which is the
// same predicate the lane's candidate query excludes on.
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

// diagnose explains a tick that opened nothing, in the order the lane's
// candidate query (evmsweep.sweepSessionCandidates) would have dropped the
// network: no asset carries the gate, no active deposit wallet exists, none
// has finished history sync, or the wallet qualified and QueueSession itself
// refused (checkpoint, signer, runtime identity, revision or policy).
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
