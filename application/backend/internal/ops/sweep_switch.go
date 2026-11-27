package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/applog"
	"fiatless/internal/models"
)

// The policy a network sweeps an asset with until a person sets one; false: it waits for a person's minimum.
// A parameter, like SweepPolicyValidator: each family's own table lives in evmsweep.
type SweepDefaults func(namespace, reference string, standard models.AssetStandard, coin string) (
	minimum, retain string, ok bool)

const (
	// Whose default a policy is: the console tells it from a person's.
	AutoSweepOperator = "system:auto-sweep"
	autoSweepReason   = "auto sweep default"
)

var ErrSweepNetworkNotFound = errors.New("network not found")

type SetSweepSwitchRequest struct {
	NetworkID uuid.UUID
	Enabled   bool
	Operator  string
	Reason    string
}

type SweepSwitch struct {
	NetworkID    uuid.UUID
	Enabled      bool
	AuditEventID uuid.UUID
	// Turned on: the active assets that still sweep nothing until a person sets their minimum.
	NeedsMinimum []uuid.UUID
	// Set by SetSweepInterval; nil is the lane's own tick.
	IntervalMinutes *int64
}

// Off keeps every policy, so on restores them. On also writes the network's defaults at once, natives first.
func SetSweepSwitch(
	ctx context.Context, db *gorm.DB, request SetSweepSwitchRequest,
	defaults SweepDefaults, validate SweepPolicyValidator,
) (SweepSwitch, error) {
	if db == nil || request.NetworkID == uuid.Nil || defaults == nil || validate == nil {
		return SweepSwitch{}, errors.New("set sweep switch requires a database, a network and the defaults")
	}
	operator, reason := strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if err := sweepReasonRefusal(reason); err != nil {
		return SweepSwitch{}, err
	}
	if !printableText(operator) {
		return SweepSwitch{}, fmt.Errorf("%w: operator must be 1 to 200 printable characters", ErrInvalidSweepPolicy)
	}
	result := SweepSwitch{NetworkID: request.NetworkID, Enabled: request.Enabled}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var found int64
		if err := tx.Raw(`SELECT count(*) FROM blockchains WHERE id = ?`, request.NetworkID).
			Scan(&found).Error; err != nil {
			return fmt.Errorf("read the network: %w", err)
		}
		if found != 1 {
			return fmt.Errorf("%w: %s", ErrSweepNetworkNotFound, request.NetworkID)
		}
		var before []bool
		if err := tx.Raw(`SELECT enabled FROM chain_sweep_switches WHERE blockchain_id = ? FOR UPDATE`,
			request.NetworkID).Scan(&before).Error; err != nil {
			return fmt.Errorf("read the network's auto sweep: %w", err)
		}
		if err := tx.Exec(`
			INSERT INTO chain_sweep_switches (blockchain_id, enabled, changed_by, change_reason)
			VALUES (?, ?, ?, ?)
			ON CONFLICT (blockchain_id) DO UPDATE
			   SET enabled = EXCLUDED.enabled, changed_by = EXCLUDED.changed_by,
			       change_reason = EXCLUDED.change_reason, updated_at = clock_timestamp()
		`, request.NetworkID, request.Enabled, operator, reason).Error; err != nil {
			return fmt.Errorf("write the network's auto sweep: %w", err)
		}
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator: operator, Action: "blockchain.sweep_switch",
			TargetType: "blockchain", TargetID: request.NetworkID.String(),
			// No row reads as on.
			Before:   map[string]any{"auto_sweep": len(before) == 0 || before[0]},
			After:    map[string]any{"auto_sweep": request.Enabled},
			Metadata: map[string]any{"reason": reason},
		})
		result.AuditEventID = auditID
		return err
	})
	if err != nil || !request.Enabled {
		return result, err
	}
	if _, err := ReconcileSweepDefaults(ctx, db, []uuid.UUID{request.NetworkID}, defaults, validate); err != nil {
		return result, err
	}
	var unpoliced []struct {
		ID        uuid.UUID            `gorm:"column:id"`
		Namespace string               `gorm:"column:namespace"`
		Standard  models.AssetStandard `gorm:"column:standard"`
		Decimals  *int                 `gorm:"column:decimals"`
	}
	if err := db.WithContext(ctx).Raw(`
		SELECT asset.id, identity.namespace, asset.standard, asset.decimals
		  FROM chain_assets AS asset
		  JOIN chain_asset_states AS state
		    ON state.chain_asset_id = asset.id AND state.blockchain_id = asset.blockchain_id
		  JOIN chain_runtime_identities AS identity ON identity.blockchain_id = asset.blockchain_id
		 WHERE asset.blockchain_id = ? AND state.state = 'active'
		   AND NOT EXISTS (SELECT 1 FROM chain_sweep_policies AS policy WHERE policy.chain_asset_id = asset.id)
		   AND NOT EXISTS (SELECT 1 FROM chain_sweep_declines AS decline WHERE decline.chain_asset_id = asset.id)
		 ORDER BY (asset.standard <> 'native'), asset.asset_key
	`, request.NetworkID).Scan(&unpoliced).Error; err != nil {
		return result, fmt.Errorf("read the assets that need a minimum: %w", err)
	}
	// Only what a person could enter a minimum for: Bitcoin's lane keeps its own, an XRPL IOU is never swept.
	for _, asset := range unpoliced {
		if _, _, err := validate(asset.Namespace, asset.Standard, asset.Decimals, "1", "0"); err == nil {
			result.NeedsMinimum = append(result.NeedsMinimum, asset.ID)
		}
	}
	return result, nil
}

// The longest pace a person may set: a week.
const MaximumSweepIntervalMinutes = 10080

type SetSweepIntervalRequest struct {
	NetworkID uuid.UUID
	// Zero clears it: the lane opens a pass on its own tick again.
	Minutes  int64
	Operator string
	Reason   string
}

// Auto sweep opens a pass for an asset only once its newest one started this long ago; Sweep now ignores it. A
// network with no switch row stays on.
func SetSweepInterval(ctx context.Context, db *gorm.DB, request SetSweepIntervalRequest) (SweepSwitch, error) {
	if db == nil || request.NetworkID == uuid.Nil {
		return SweepSwitch{}, errors.New("set sweep interval requires a database and a network")
	}
	operator, reason := strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if err := sweepReasonRefusal(reason); err != nil {
		return SweepSwitch{}, err
	}
	if !printableText(operator) {
		return SweepSwitch{}, fmt.Errorf("%w: operator must be 1 to 200 printable characters", ErrInvalidSweepPolicy)
	}
	if request.Minutes < 0 || request.Minutes > MaximumSweepIntervalMinutes {
		return SweepSwitch{}, fmt.Errorf("%w: the interval is 1 to %d minutes, or 0 to sweep on every tick",
			ErrInvalidSweepPolicy, MaximumSweepIntervalMinutes)
	}
	var minutes *int64
	if request.Minutes > 0 {
		minutes = &request.Minutes
	}
	result := SweepSwitch{NetworkID: request.NetworkID, Enabled: true, IntervalMinutes: minutes}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var found int64
		if err := tx.Raw(`SELECT count(*) FROM blockchains WHERE id = ?`, request.NetworkID).
			Scan(&found).Error; err != nil {
			return fmt.Errorf("read the network: %w", err)
		}
		if found != 1 {
			return fmt.Errorf("%w: %s", ErrSweepNetworkNotFound, request.NetworkID)
		}
		var before []struct {
			Enabled         bool   `gorm:"column:enabled"`
			IntervalMinutes *int64 `gorm:"column:interval_minutes"`
		}
		if err := tx.Raw(`SELECT enabled, interval_minutes FROM chain_sweep_switches WHERE blockchain_id = ? FOR UPDATE`,
			request.NetworkID).Scan(&before).Error; err != nil {
			return fmt.Errorf("read the network's auto sweep: %w", err)
		}
		var previous *int64
		if len(before) == 1 {
			result.Enabled, previous = before[0].Enabled, before[0].IntervalMinutes
		}
		if err := tx.Exec(`
			INSERT INTO chain_sweep_switches (blockchain_id, enabled, interval_minutes, changed_by, change_reason)
			VALUES (?, true, ?, ?, ?)
			ON CONFLICT (blockchain_id) DO UPDATE
			   SET interval_minutes = EXCLUDED.interval_minutes, changed_by = EXCLUDED.changed_by,
			       change_reason = EXCLUDED.change_reason, updated_at = clock_timestamp()
		`, request.NetworkID, minutes, operator, reason).Error; err != nil {
			return fmt.Errorf("write the network's auto sweep interval: %w", err)
		}
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator: operator, Action: "blockchain.sweep_interval",
			TargetType: "blockchain", TargetID: request.NetworkID.String(),
			Before:   map[string]any{"interval_minutes": previous},
			After:    map[string]any{"interval_minutes": minutes},
			Metadata: map[string]any{"reason": reason},
		})
		result.AuditEventID = auditID
		return err
	})
	return result, err
}

// Each active asset of the networks with no policy, no person's decline and its network's auto sweep on gets its
// family's default, one asset per transaction, natives first: a token's fee is paid by its network's native.
func ReconcileSweepDefaults(
	ctx context.Context, db *gorm.DB, networkIDs []uuid.UUID,
	defaults SweepDefaults, validate SweepPolicyValidator,
) (int, error) {
	if db == nil || defaults == nil || validate == nil {
		return 0, errors.New("reconcile sweep defaults requires a database and the defaults")
	}
	if len(networkIDs) == 0 {
		return 0, nil
	}
	var candidates []struct {
		ID        uuid.UUID            `gorm:"column:id"`
		Namespace string               `gorm:"column:namespace"`
		Reference string               `gorm:"column:reference"`
		Standard  models.AssetStandard `gorm:"column:standard"`
		Coin      string               `gorm:"column:coin"`
		AssetKey  string               `gorm:"column:asset_key"`
	}
	if err := db.WithContext(ctx).Raw(`
		SELECT asset.id, identity.namespace, identity.reference, asset.standard, coin.code AS coin, asset.asset_key
		  FROM chain_assets AS asset
		  JOIN chain_asset_states AS state
		    ON state.chain_asset_id = asset.id AND state.blockchain_id = asset.blockchain_id
		  JOIN coins AS coin ON coin.id = asset.coin_id
		  JOIN chain_runtime_identities AS identity ON identity.blockchain_id = asset.blockchain_id
		 WHERE asset.blockchain_id IN ? AND state.state = 'active'
		   AND NOT EXISTS (SELECT 1 FROM chain_sweep_policies AS policy WHERE policy.chain_asset_id = asset.id)
		   AND NOT EXISTS (SELECT 1 FROM chain_sweep_declines AS decline WHERE decline.chain_asset_id = asset.id)
		   AND NOT EXISTS (
		       SELECT 1 FROM chain_sweep_switches AS switch
		        WHERE switch.blockchain_id = asset.blockchain_id AND NOT switch.enabled)
		 ORDER BY asset.blockchain_id, (asset.standard <> 'native'), asset.id
	`, networkIDs).Scan(&candidates).Error; err != nil {
		return 0, fmt.Errorf("read the assets a default may sweep: %w", err)
	}
	written := 0
	for _, candidate := range candidates {
		minimum, retain, ok := defaults(candidate.Namespace, candidate.Reference, candidate.Standard, candidate.Coin)
		if !ok {
			continue
		}
		_, wrote, err := setSweepPolicy(ctx, db, SetSweepPolicyRequest{
			ChainAssetID: candidate.ID, MinimumSweepAmount: minimum, RetainAmount: retain,
			Operator: AutoSweepOperator, Reason: autoSweepReason,
		}, validate, true)
		switch {
		// No native policy, or the asset left since the read: it waits for a person or the next tick.
		case errors.Is(err, ErrTokenSweepNeedsNative), errors.Is(err, ErrAssetNotActive),
			errors.Is(err, ErrAssetNotAdmitted):
			continue
		// A default this asset's decimals cannot hold: named, and the others go on.
		case errors.Is(err, ErrInvalidSweepPolicy):
			applog.L().Error("the default sweep policy does not fit this asset; it waits for a person's minimum",
				"chain_asset_id", candidate.ID, "asset_key", candidate.AssetKey, "error", err)
			continue
		case err != nil:
			return written, err
		case wrote:
			written++
		}
	}
	return written, nil
}
