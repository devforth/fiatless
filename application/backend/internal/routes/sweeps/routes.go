// Package sweeps is the operator control of sweeping, in both modes: policies, a network's Auto sweep, Sweep now and
// the list of a network's sweeps.
package sweeps

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"

	"fiatless/internal/apiauth"
	"fiatless/internal/apperr"
	"fiatless/internal/ledger"
	"fiatless/internal/ops"
	"fiatless/internal/outbound"
	"fiatless/internal/routes"
	sweeprules "fiatless/internal/sweeps"
	"fiatless/pkg/utils"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Sweep now on a lane that opens its own work, Bitcoin's consolidation run: past the network's auto sweep switch.
type SessionOpener interface {
	QueueSessionsNow(context.Context, uuid.UUID) error
}

// Sweep now on a network the planner plans: what the pass queued, and why the rest queued nothing.
type Runner interface {
	RunNow(context.Context, uuid.UUID) (sweeprules.Outcome, error)
}

var _ Runner = (*sweeprules.Planner)(nil)

// A lane this process left out: the network page names why, and Sweep now refuses it as lane_disabled.
type SkippedLane interface{ SweepLaneSkipped() string }

// A lane whose network's payouts spend only what it sweeps in (Bitcoin's): its Auto sweep may not be turned off.
func PayoutsNeedAutoSweep(opener SessionOpener) bool {
	coupled, ok := opener.(interface{ PayoutsNeedAutoSweep() bool })
	return ok && coupled.PayoutsNeedAutoSweep()
}

// The network's lane, or why none runs here ("" with no lane at all).
func (h *Handler) lane(networkID uuid.UUID) (SessionOpener, string) {
	opener, ok := h.openers[networkID]
	if skipped, left := opener.(SkippedLane); left {
		return nil, skipped.SweepLaneSkipped()
	}
	if !ok {
		return nil, ""
	}
	return opener, ""
}

// A network absent from openers has no lane here; an opener that is also a Runner answers through RunNow. minimums: a
// lane's native minimum kept in its own setting instead of a policy row.
type Handler struct {
	db       *gorm.DB
	openers  map[uuid.UUID]SessionOpener
	minimums map[uuid.UUID]string
}

func NewHandler(db *gorm.DB, openers map[uuid.UUID]SessionOpener, minimums map[uuid.UUID]string) *Handler {
	return &Handler{db: db, openers: openers, minimums: minimums}
}

func (h *Handler) Register(router *routes.Router) {
	router.Handle("POST /api/v1/sweeps/sessions", apperr.Wrap(h.SweepNow))
	router.Handle("GET /api/v1/sweeps", apperr.Wrap(h.ListSweeps))
	router.Handle("GET /api/v1/sweeps/assets", apperr.Wrap(h.ListAssets))
	router.Handle("POST /api/v1/sweeps/assets/{asset_id}", apperr.Wrap(h.SetAssetPolicy))
	router.Handle("POST /api/v1/sweeps/networks/{network_id}", apperr.Wrap(h.SetNetworkSwitch))
}

// What Sweep now queued, and why the rest queued nothing, most first. A lane that opens its own work answers the run
// it has open.
type SweepNowResponse struct {
	NetworkID uuid.UUID     `json:"network_id"`
	Queued    []uuid.UUID   `json:"queued"`
	Reasons   []SweepReason `json:"reasons"`
}

// A reason (sweeps.Reason*) and how many wallet assets it names.
type SweepReason struct {
	Reason string `json:"reason"`
	Count  int    `json:"count"`
}

// A sweep, a gas top-up or a Bitcoin consolidation (kind), in its asset's units; the fee in the network's coin.
type Sweep struct {
	ID                 uuid.UUID  `gorm:"column:id" json:"id"`
	NetworkID          uuid.UUID  `gorm:"column:blockchain_id" json:"network_id"`
	Kind               string     `gorm:"column:kind" json:"kind"`
	ChainAssetID       uuid.UUID  `gorm:"column:chain_asset_id" json:"asset_id"`
	AssetKey           string     `gorm:"column:asset_key" json:"asset_key"`
	Symbol             string     `gorm:"column:symbol" json:"symbol"`
	SourceAddress      *string    `gorm:"column:source_address" json:"source_address"`
	DestinationAddress string     `gorm:"column:destination_address" json:"destination_address"`
	Amount             *string    `gorm:"column:amount" json:"amount"`
	Fee                *string    `gorm:"column:fee" json:"fee"`
	Status             string     `gorm:"column:status" json:"status"`
	TxHash             *string    `gorm:"column:tx_hash" json:"tx_hash"`
	FailureCode        *string    `gorm:"column:failure_code" json:"failure_code"`
	WaitingCode        *string    `gorm:"column:waiting_code" json:"waiting_code"`
	AfterWithdrawalID  *uuid.UUID `gorm:"column:after_withdrawal_id" json:"after_withdrawal_id"`
	CreatedAt          time.Time  `gorm:"column:created_at" json:"created_at"`
	CompletedAt        *time.Time `gorm:"column:completed_at" json:"completed_at"`
}

type SweepsResponse struct {
	NetworkID uuid.UUID `json:"network_id"`
	Sweeps    []Sweep   `json:"sweeps"`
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
	// Why no lane runs for the network in this process, when it was left out for a reason; null otherwise.
	LaneReason *string `json:"lane_reason"`
	AutoSweep  bool    `json:"auto_sweep"`
	// Payouts here spend only the treasury, which only sweeps fill: Auto sweep off is a warning.
	PayoutsNeedAutoSweep bool `json:"payouts_need_auto_sweep"`
	// Auto sweep's pace; null opens a pass on every tick of the lane.
	IntervalMinutes *int64     `json:"interval_minutes"`
	OpensNow        bool       `json:"opens_now"`
	LastSweepAt     *time.Time `json:"last_sweep_at"`
	Assets          []Asset    `json:"assets"`
}

type SweepNowRequest struct {
	NetworkID uuid.UUID `json:"network_id"`
}

type SetAssetPolicyRequest struct {
	SweepEnabled       *bool  `json:"sweep_enabled"`
	MinimumSweepAmount string `json:"minimum_sweep_amount"`
	RetainAmount       string `json:"retain_amount"`
	Reason             string `json:"reason"`
}

type AssetPolicyResponse struct {
	ChainAssetID       uuid.UUID `json:"asset_id"`
	SweepEnabled       bool      `json:"sweep_enabled"`
	MinimumSweepAmount *string   `json:"minimum_sweep_amount"`
	RetainAmount       *string   `json:"retain_amount"`
	AuditEventID       uuid.UUID `json:"audit_event_id"`
}

const (
	reasonLaneDisabled      = "lane_disabled"
	reasonAssetNotActive    = "asset_not_active"
	reasonNativePolicyFirst = "native_policy_required"
	reasonTokenPolicies     = "token_policies_remain"
	reasonNoSweepPolicy     = "no_sweep_policy"
	reasonPayoutsNeedSweep  = "payouts_need_auto_sweep"
)

// How many of a network's newest sweeps the list answers.
const listedSweeps = 50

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

// A pass past the network's switch and interval, never past the fresh-address rule: the rows it queued, or why not.
func (h *Handler) SweepNow(w http.ResponseWriter, r *http.Request) error {
	var payload *SweepNowRequest
	if err := routes.DecodeJSON(r, &payload); err != nil {
		return err
	}
	if payload == nil || payload.NetworkID == uuid.Nil {
		return apperr.E(apperr.Invalid, "network_id is required", nil)
	}
	if err := h.requireNetwork(r.Context(), payload.NetworkID); err != nil {
		return err
	}
	const noLane = "no sweep lane runs for this network in this process; nothing here would sweep it"
	opener, skipped := h.lane(payload.NetworkID)
	if opener == nil && skipped != "" {
		return refuse(w, r, reasonLaneDisabled, noLane+": "+skipped)
	}
	if opener == nil {
		return refuse(w, r, reasonLaneDisabled, noLane)
	}
	answer := SweepNowResponse{NetworkID: payload.NetworkID, Queued: []uuid.UUID{}, Reasons: []SweepReason{}}
	if runner, ok := opener.(Runner); ok {
		outcome, err := runner.RunNow(r.Context(), payload.NetworkID)
		switch {
		case errors.Is(err, sweeprules.ErrUnplannedNetwork):
			return refuse(w, r, reasonLaneDisabled, noLane)
		case err != nil:
			return apperr.E(apperr.Internal, "could not run the network's sweep pass", err)
		}
		answer.Queued = append(answer.Queued, outcome.Queued...)
		for reason, count := range outcome.Reasons {
			answer.Reasons = append(answer.Reasons, SweepReason{Reason: reason, Count: count})
		}
		slices.SortFunc(answer.Reasons, func(a, b SweepReason) int {
			return cmp.Or(cmp.Compare(b.Count, a.Count), strings.Compare(a.Reason, b.Reason))
		})
		return utils.RespondWithJSON(w, http.StatusOK, answer)
	}
	if err := opener.QueueSessionsNow(r.Context(), payload.NetworkID); err != nil {
		return apperr.E(apperr.Internal, "could not open the network's sweep", err)
	}
	if err := h.db.WithContext(r.Context()).Raw(`
		SELECT id FROM bitcoin_sweep_runs
		 WHERE blockchain_id = ? AND status IN ('queued', 'signing', 'broadcast')`, payload.NetworkID).
		Scan(&answer.Queued).Error; err != nil {
		return apperr.E(apperr.Internal, "could not read the network's open sweep", err)
	}
	return utils.RespondWithJSON(w, http.StatusOK, answer)
}

// The network's newest sweeps, gas top-ups and Bitcoin consolidation runs, newest first; a pass that queued nothing
// left no row.
func (h *Handler) ListSweeps(w http.ResponseWriter, r *http.Request) error {
	networkID, err := h.networkQuery(r)
	if err != nil {
		return err
	}
	sweeps := make([]Sweep, 0)
	// A queued sweep waits on its gas top-up while its lane's claim does (outbound.ToppedUp), else on its last
	// recorded wait, a code. The page's rows only, each landed transaction and top-up read by its key.
	if err := h.db.WithContext(r.Context()).Raw(`
		SELECT move.id, move.blockchain_id, move.kind, move.chain_asset_id, asset.asset_key,
		       COALESCE(coin.symbol, '') AS symbol, move.source_address, move.destination_address,
		       move.amount::text AS amount,
		       (SELECT landed.fee::text FROM chain_transactions AS landed WHERE landed.id = move.chain_transaction_id)
		           AS fee,
		       move.status, move.tx_hash, move.failure_code,
		       CASE WHEN move.status = 'queued' THEN
		            CASE WHEN NOT `+outbound.ToppedUp("move")+` THEN 'gas_top_up' ELSE move.last_error END
		       END AS waiting_code,
		       move.after_withdrawal_id, move.created_at, move.completed_at
		  FROM (SELECT * FROM withdrawals
		         WHERE blockchain_id = ? AND kind <> 'payout'
		         ORDER BY created_at DESC, id DESC
		         LIMIT ?) AS move
		  JOIN chain_assets AS asset ON asset.id = move.chain_asset_id
		  LEFT JOIN coins AS coin ON coin.id = asset.coin_id
		 ORDER BY move.created_at DESC, move.id DESC`, networkID, listedSweeps).Scan(&sweeps).Error; err != nil {
		return apperr.E(apperr.Internal, "could not list the network's sweeps", err)
	}
	runs, err := h.consolidations(r.Context(), networkID)
	if err != nil {
		return err
	}
	sweeps = append(sweeps, runs...)
	slices.SortFunc(sweeps, func(a, b Sweep) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), strings.Compare(b.ID.String(), a.ID.String()))
	})
	return utils.RespondWithJSON(w, http.StatusOK, SweepsResponse{
		NetworkID: networkID, Sweeps: sweeps[:min(len(sweeps), listedSweeps)],
	})
}

// Bitcoin's runs, each with its newest signed version's amount, fee and transaction once it has one.
// shortcut: no listing index, as at most one run opens per open interval; add one if runs ever open faster.
func (h *Handler) consolidations(ctx context.Context, networkID uuid.UUID) ([]Sweep, error) {
	var runs []struct {
		Sweep
		TreasurySat *int64 `gorm:"column:treasury_sat"`
		FeeSat      *int64 `gorm:"column:fee_sat"`
	}
	if err := h.db.WithContext(ctx).Raw(`
		SELECT run.id, run.blockchain_id, 'consolidation' AS kind, run.chain_asset_id, asset.asset_key,
		       COALESCE(coin.symbol, '') AS symbol, run.treasury_address AS destination_address,
		       signed.treasury_sat, signed.fee_sat, run.status, signed.txid AS tx_hash, run.failure_code,
		       run.created_at, CASE WHEN run.status IN ('confirmed', 'failed') THEN run.updated_at END AS completed_at
		  FROM bitcoin_sweep_runs AS run
		  JOIN chain_assets AS asset ON asset.id = run.chain_asset_id
		  LEFT JOIN coins AS coin ON coin.id = asset.coin_id
		  LEFT JOIN LATERAL (
		        SELECT intent.treasury_sat, intent.fee_sat, intent.txid FROM bitcoin_sweep_intents AS intent
		         WHERE intent.run_id = run.id ORDER BY intent.created_at DESC LIMIT 1) AS signed ON TRUE
		 WHERE run.blockchain_id = ?
		 ORDER BY run.created_at DESC, run.id DESC
		 LIMIT ?`, networkID, listedSweeps).Scan(&runs).Error; err != nil {
		return nil, apperr.E(apperr.Internal, "could not list the network's consolidations", err)
	}
	sweeps := make([]Sweep, 0, len(runs))
	for _, run := range runs {
		run.Amount, run.Fee = satoshis(run.TreasurySat), satoshis(run.FeeSat)
		sweeps = append(sweeps, run.Sweep)
	}
	return sweeps, nil
}

func satoshis(sat *int64) *string {
	if sat == nil {
		return nil
	}
	amount, err := ledger.ExactAmountFromAtomic(big.NewInt(*sat), 8)
	if err != nil {
		return nil
	}
	text := amount.String()
	return &text
}

func (h *Handler) ListAssets(w http.ResponseWriter, r *http.Request) error {
	networkID, err := h.networkQuery(r)
	if err != nil {
		return err
	}
	assets := make([]Asset, 0)
	result := h.db.WithContext(r.Context()).Raw(`
		SELECT asset.id, asset.asset_key, asset.standard, coin.symbol, coin.name,
		       asset.state, COALESCE(policy.enabled AND asset.state = 'active', false) AS sweep_enabled,
		       asset.updated_at,
		       policy.minimum_sweep_amount::text AS minimum_sweep_amount,
		       policy.retain_amount::text AS retain_amount,
		       CASE WHEN policy.created_by = ? THEN 'default' WHEN policy.created_by IS NOT NULL THEN 'set' END
		           AS source,
		       COALESCE(NOT policy.enabled, false) AS declined
		  FROM chain_assets AS asset
		  JOIN coins AS coin ON coin.id = asset.coin_id
		  LEFT JOIN chain_sweep_policies AS policy ON policy.chain_asset_id = asset.id
		 WHERE asset.blockchain_id = ?
		 ORDER BY (asset.standard <> 'native'), coin.symbol, asset.asset_key
	`, ops.AutoSweepOperator, networkID).Scan(&assets)
	if result.Error != nil {
		return apperr.E(apperr.Internal, "could not list the network's assets", result.Error)
	}
	// A lane that keeps its own native minimum shows it where a policy would be, and sweeps it while it runs.
	if minimum, kept := h.minimums[networkID]; kept {
		for index := range assets {
			if assets[index].Standard == "native" && assets[index].MinimumSweepAmount == nil {
				retain, source := "0", "default"
				assets[index].MinimumSweepAmount, assets[index].RetainAmount = &minimum, &retain
				assets[index].Source = &source
				assets[index].SweepEnabled = assets[index].State == "active"
			}
		}
	}
	// The newest confirmed sweep, by idx_withdrawals_last_sweep, or confirmed run: a network runs one at a time.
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
		           (SELECT sweep.completed_at FROM withdrawals AS sweep
		             WHERE sweep.blockchain_id = ? AND sweep.kind = 'sweep' AND sweep.status = 'confirmed'
		             ORDER BY sweep.completed_at DESC LIMIT 1),
		           (SELECT run.updated_at FROM bitcoin_sweep_runs AS run
		             WHERE run.blockchain_id = ? AND run.status = 'confirmed'
		             ORDER BY run.updated_at DESC LIMIT 1)) AS last_sweep_at
	`, networkID, networkID, networkID, networkID).Scan(&state).Error; err != nil {
		return apperr.E(apperr.Internal, "could not read the network's sweeping", err)
	}
	opener, skipped := h.lane(networkID)
	laneEnabled := opener != nil
	var laneReason *string
	if skipped != "" {
		laneReason = &skipped
	}
	return utils.RespondWithJSON(w, http.StatusOK, AssetsResponse{
		NetworkID: networkID, LaneEnabled: laneEnabled, LaneReason: laneReason, AutoSweep: state.AutoSweep,
		PayoutsNeedAutoSweep: PayoutsNeedAutoSweep(opener), IntervalMinutes: state.IntervalMinutes,
		OpensNow: laneEnabled, LastSweepAt: state.LastSweepAt, Assets: assets,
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
	// CONSOLE-23: the treasury such payouts spend fills only by this lane's sweeps.
	if opener, _ := h.lane(networkID); payload.Enabled != nil && !*payload.Enabled && PayoutsNeedAutoSweep(opener) {
		return refuse(w, r, reasonPayoutsNeedSweep, "this network's payouts spend only its treasury, which "+
			"only its sweeps fill: with Auto sweep off every payout would fail while deposits stay unswept. "+
			"Turn payouts off first (BITCOIN_OUTBOUND_ENABLED) and recreate the api")
	}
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
	chainAssetID, err := uuid.Parse(r.PathValue("asset_id"))
	if err != nil {
		return apperr.E(apperr.Invalid, "invalid asset id", err)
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

var errNoNetwork = errors.New("no such network")

// A filter naming no network is the request's mistake, as on the merchant API: 400 with error.field.
func (h *Handler) networkQuery(r *http.Request) (uuid.UUID, error) {
	networkID, err := uuid.Parse(r.URL.Query().Get("network_id"))
	if err != nil || networkID == uuid.Nil {
		return uuid.Nil, apperr.FieldE("network_id", "network_id must be a uuid", err)
	}
	if err := h.requireNetwork(r.Context(), networkID); errors.Is(err, errNoNetwork) {
		return uuid.Nil, apperr.FieldE("network_id", "network_id names no network on this install", err)
	} else if err != nil {
		return uuid.Nil, err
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
		return apperr.E(apperr.NotFound, "network not found", errNoNetwork)
	}
	return nil
}
