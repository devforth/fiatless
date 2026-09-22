package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/models"
)

// SetSweepPolicyRequest is one operator decision: this asset may be swept once
// a deposit wallet holds at least MinimumSweepAmount of it, leaving
// RetainAmount behind.
type SetSweepPolicyRequest struct {
	ChainAssetID       uuid.UUID
	MinimumSweepAmount string
	RetainAmount       string
	Operator           string
	Reason             string
}

// SweepPolicyValidator is evmsweep.ValidateEnteredPolicy. It is a parameter
// because evmsweep imports packages whose tests import ops.
type SweepPolicyValidator func(
	namespace string, standard models.AssetStandard, decimals *int, minimum, retain string,
) (string, string, error)

var (
	// ErrTokenSweepNeedsNative: a token's sweep needs a native policy first.
	ErrTokenSweepNeedsNative = errors.New(
		"sweeping a token needs a sweep policy on the network's native asset first, " +
			"because the native asset pays the token transfer's fee")
	// ErrNativeSweepHasTokens: the native policy funds every token sweep on its network.
	ErrNativeSweepHasTokens = errors.New(
		"the native asset pays every token sweep's fee on this network; " +
			"stop sweeping these tokens first")
	ErrNoSweepPolicy      = errors.New("this asset has no sweep policy")
	ErrInvalidSweepPolicy = errors.New("sweep policy refused")
)

// SweepPolicy is the policy as written, amounts canonical.
type SweepPolicy struct {
	ChainAssetID       uuid.UUID
	BlockchainID       uuid.UUID
	AssetKey           string
	MinimumSweepAmount string
	RetainAmount       string
	AuditEventID       uuid.UUID
}

// SetSweepPolicy grants the sweep capability and sets the policy in one
// transaction, refusing anything the lane would later skip in silence.
func SetSweepPolicy(
	ctx context.Context, db *gorm.DB, request SetSweepPolicyRequest, validate SweepPolicyValidator,
) (SweepPolicy, error) {
	if db == nil || request.ChainAssetID == uuid.Nil || validate == nil {
		return SweepPolicy{}, errors.New("set sweep policy requires a database and an asset")
	}
	operator, reason := strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if operator == "" || reason == "" {
		return SweepPolicy{}, errors.New("set sweep policy requires an operator and a reason")
	}

	var result SweepPolicy
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Locked so a concurrent quarantine cannot leave a policy on an unsweepable asset.
		var asset struct {
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			AssetKey     string    `gorm:"column:asset_key"`
			Standard     string    `gorm:"column:standard"`
			Decimals     *int      `gorm:"column:decimals"`
			State        string    `gorm:"column:state"`
			SweepEnabled bool      `gorm:"column:sweep_enabled"`
			Namespace    string    `gorm:"column:namespace"`
		}
		found := tx.Raw(`
			SELECT asset_state.blockchain_id, asset.asset_key, asset.standard,
			       asset.decimals, asset_state.state, asset_state.sweep_enabled,
			       identity.namespace
			  FROM chain_asset_states AS asset_state
			  JOIN chain_assets AS asset
			    ON asset.id = asset_state.chain_asset_id
			   AND asset.blockchain_id = asset_state.blockchain_id
			  JOIN chain_runtime_identities AS identity
			    ON identity.blockchain_id = asset_state.blockchain_id
			 WHERE asset_state.chain_asset_id = ?
			   FOR UPDATE OF asset_state
		`, request.ChainAssetID).Scan(&asset)
		if found.Error != nil {
			return fmt.Errorf("load asset: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return fmt.Errorf("%w: %s", ErrAssetNotAdmitted, request.ChainAssetID)
		}
		if asset.State != string(models.ChainAssetStateActive) {
			return fmt.Errorf("%w: %s is %s", ErrAssetNotActive, request.ChainAssetID, asset.State)
		}

		// A token's sweep is funded by a native leg, so it needs a native policy.
		// KEY SHARE: a concurrent RemoveSweepPolicy cannot delete it under us.
		if asset.Standard != string(models.AssetStandardNative) {
			var nativePolicies []uuid.UUID
			if err := tx.Raw(`
				SELECT policy.chain_asset_id
				  FROM chain_sweep_policies AS policy
				  JOIN chain_assets AS native
				    ON native.id = policy.chain_asset_id
				   AND native.blockchain_id = policy.blockchain_id
				 WHERE policy.blockchain_id = ? AND native.standard = 'native'
				   FOR KEY SHARE OF policy
			`, asset.BlockchainID).Scan(&nativePolicies).Error; err != nil {
				return fmt.Errorf("check the native sweep policy: %w", err)
			}
			if len(nativePolicies) == 0 {
				return fmt.Errorf("%w: %s", ErrTokenSweepNeedsNative, asset.AssetKey)
			}
		}

		minimum, retain, err := validate(
			asset.Namespace, models.AssetStandard(asset.Standard), asset.Decimals,
			request.MinimumSweepAmount, request.RetainAmount)
		if err != nil {
			return fmt.Errorf("%w for %s: %v", ErrInvalidSweepPolicy, asset.AssetKey, err)
		}

		var before struct {
			Minimum *string `gorm:"column:minimum_sweep_amount"`
			Retain  *string `gorm:"column:retain_amount"`
		}
		if err := tx.Raw(`
			SELECT minimum_sweep_amount::text AS minimum_sweep_amount,
			       retain_amount::text AS retain_amount
			  FROM chain_sweep_policies WHERE chain_asset_id = ?
		`, request.ChainAssetID).Scan(&before).Error; err != nil {
			return fmt.Errorf("load the current sweep policy: %w", err)
		}

		// The capability first: the policy's own trigger refuses a row on an
		// asset without it.
		if !asset.SweepEnabled {
			if err := tx.Exec(`
				UPDATE chain_asset_states
				   SET sweep_enabled = TRUE, updated_at = clock_timestamp()
				 WHERE chain_asset_id = ?
			`, request.ChainAssetID).Error; err != nil {
				return fmt.Errorf("grant the sweep capability: %w", err)
			}
		}
		if err := tx.Exec(`
			INSERT INTO chain_sweep_policies (
				chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount,
				created_by, change_reason
			) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (chain_asset_id) DO UPDATE
			   SET minimum_sweep_amount = EXCLUDED.minimum_sweep_amount,
			       retain_amount = EXCLUDED.retain_amount,
			       created_by = EXCLUDED.created_by,
			       change_reason = EXCLUDED.change_reason
		`, request.ChainAssetID, asset.BlockchainID, minimum, retain,
			operator, reason).Error; err != nil {
			return fmt.Errorf("write the sweep policy: %w", err)
		}

		auditID, err := recordAuditTx(tx, auditEntry{
			Operator:   operator,
			Action:     "chain_asset.sweep_policy",
			TargetType: "chain_asset",
			TargetID:   request.ChainAssetID.String(),
			Before: map[string]any{
				"sweep_enabled":        asset.SweepEnabled,
				"minimum_sweep_amount": before.Minimum,
				"retain_amount":        before.Retain,
			},
			After: map[string]any{
				"sweep_enabled":        true,
				"minimum_sweep_amount": minimum,
				"retain_amount":        retain,
			},
			Metadata: map[string]any{
				"reason": reason, "blockchain_id": asset.BlockchainID.String(),
				"asset_key": asset.AssetKey,
			},
		})
		if err != nil {
			return err
		}
		result = SweepPolicy{
			ChainAssetID: request.ChainAssetID, BlockchainID: asset.BlockchainID,
			AssetKey: asset.AssetKey, MinimumSweepAmount: minimum, RetainAmount: retain,
			AuditEventID: auditID,
		}
		return nil
	})
	if err != nil {
		return SweepPolicy{}, err
	}
	return result, nil
}

// RemoveSweepPolicyRequest stops sweeping one asset.
type RemoveSweepPolicyRequest struct {
	ChainAssetID uuid.UUID
	Operator     string
	Reason       string
}

// RemoveSweepPolicy deletes the policy and withdraws the sweep capability in
// one transaction; the lane's next tick opens nothing for the asset.
func RemoveSweepPolicy(
	ctx context.Context, db *gorm.DB, request RemoveSweepPolicyRequest,
) (uuid.UUID, error) {
	if db == nil || request.ChainAssetID == uuid.Nil {
		return uuid.Nil, errors.New("remove sweep policy requires a database and an asset")
	}
	operator, reason := strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if operator == "" || reason == "" {
		return uuid.Nil, errors.New("remove sweep policy requires an operator and a reason")
	}

	var auditID uuid.UUID
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var policy struct {
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			AssetKey     string    `gorm:"column:asset_key"`
			Standard     string    `gorm:"column:standard"`
			Minimum      string    `gorm:"column:minimum_sweep_amount"`
			Retain       string    `gorm:"column:retain_amount"`
		}
		found := tx.Raw(`
			SELECT policy.blockchain_id, asset.asset_key, asset.standard,
			       policy.minimum_sweep_amount::text AS minimum_sweep_amount,
			       policy.retain_amount::text AS retain_amount
			  FROM chain_asset_states AS asset_state
			  JOIN chain_assets AS asset
			    ON asset.id = asset_state.chain_asset_id
			   AND asset.blockchain_id = asset_state.blockchain_id
			  JOIN chain_sweep_policies AS policy
			    ON policy.chain_asset_id = asset_state.chain_asset_id
			 WHERE asset_state.chain_asset_id = ?
			   FOR UPDATE OF asset_state, policy
		`, request.ChainAssetID).Scan(&policy)
		if found.Error != nil {
			return fmt.Errorf("load sweep policy: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return fmt.Errorf("%w: %s", ErrNoSweepPolicy, request.ChainAssetID)
		}

		if policy.Standard == string(models.AssetStandardNative) {
			var tokens []string
			if err := tx.Raw(`
				SELECT token.asset_key
				  FROM chain_sweep_policies AS token_policy
				  JOIN chain_assets AS token
				    ON token.id = token_policy.chain_asset_id
				   AND token.blockchain_id = token_policy.blockchain_id
				 WHERE token_policy.blockchain_id = ? AND token.standard <> 'native'
				 ORDER BY token.asset_key
			`, policy.BlockchainID).Scan(&tokens).Error; err != nil {
				return fmt.Errorf("check token sweep policies: %w", err)
			}
			if len(tokens) > 0 {
				return fmt.Errorf("%w: %s", ErrNativeSweepHasTokens, strings.Join(tokens, ", "))
			}
		}

		// The policy first: its trigger refuses withdrawing the capability under it.
		if err := tx.Exec(`DELETE FROM chain_sweep_policies WHERE chain_asset_id = ?`,
			request.ChainAssetID).Error; err != nil {
			return fmt.Errorf("delete the sweep policy: %w", err)
		}
		if err := tx.Exec(`
			UPDATE chain_asset_states
			   SET sweep_enabled = FALSE, updated_at = clock_timestamp()
			 WHERE chain_asset_id = ?
		`, request.ChainAssetID).Error; err != nil {
			return fmt.Errorf("withdraw the sweep capability: %w", err)
		}

		id, err := recordAuditTx(tx, auditEntry{
			Operator:   operator,
			Action:     "chain_asset.sweep_policy_removed",
			TargetType: "chain_asset",
			TargetID:   request.ChainAssetID.String(),
			Before: map[string]any{
				"sweep_enabled":        true,
				"minimum_sweep_amount": policy.Minimum,
				"retain_amount":        policy.Retain,
			},
			After: map[string]any{"sweep_enabled": false},
			Metadata: map[string]any{
				"reason": reason, "blockchain_id": policy.BlockchainID.String(),
				"asset_key": policy.AssetKey,
			},
		})
		if err != nil {
			return err
		}
		auditID = id
		return nil
	})
	if err != nil {
		return uuid.Nil, err
	}
	return auditID, nil
}
