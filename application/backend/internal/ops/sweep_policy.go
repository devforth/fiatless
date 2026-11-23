package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/models"
)

type SetSweepPolicyRequest struct {
	ChainAssetID       uuid.UUID
	MinimumSweepAmount string
	RetainAmount       string
	Operator           string
	Reason             string
}

// A parameter, not an import: evmsweep imports packages whose tests import ops.
type SweepPolicyValidator func(
	namespace string, standard models.AssetStandard, decimals *int, minimum, retain string,
) (string, string, error)

// The terminal's validator, set by main for the same reason.
var SweepPolicyRules SweepPolicyValidator

var (
	ErrTokenSweepNeedsNative = errors.New(
		"sweeping a token needs a sweep policy on the network's native asset first, " +
			"because the native asset pays the token transfer's fee")
	ErrNativeSweepHasTokens = errors.New(
		"the native asset pays every token sweep's fee on this network; " +
			"stop sweeping these tokens first")
	ErrNoSweepPolicy      = errors.New("this asset has no sweep policy")
	ErrInvalidSweepPolicy = errors.New("sweep policy refused")
	// Both doors share them: the console's route and the terminal's set-sweep-policy and remove-sweep-policy.
	ErrInvalidSweepReason = fmt.Errorf("%w: reason must be 1 to 200 printable characters", ErrInvalidSweepPolicy)
	ErrSweepReasonNotUTF8 = fmt.Errorf("%w: reason is not UTF-8 text; check the terminal's encoding",
		ErrInvalidSweepPolicy)
)

// Characters, not bytes: letters, marks, numbers, punctuation, symbols and spaces only (no control or format
// character, no line or paragraph separator, nothing unassigned), and at least one a reader can see.
func printableText(text string) bool { return printableWithin(text, 200) }

// The console's doors refuse by the same rule before anything reaches ops.
func PrintableText(text string) bool { return printableText(text) }

func printableWithin(text string, limit int) bool {
	return text != "" && utf8.ValidString(text) && utf8.RuneCountInString(text) <= limit &&
		!strings.ContainsFunc(text, func(r rune) bool { return !unicode.IsGraphic(r) }) &&
		strings.ContainsFunc(text, func(r rune) bool {
			// The blanks the passphrase rule names render as nothing, though they are letters or symbols.
			return unicode.In(r, unicode.L, unicode.N, unicode.P, unicode.S) && r != '\u2800' &&
				!unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r)
		})
}

// Every door's operator and reason end on an audit row; "" when both may.
func auditTextRefusal(operator, reason string, limit int) string {
	if !printableText(operator) {
		return "operator must be 1 to 200 printable characters"
	}
	if !printableWithin(reason, limit) {
		return fmt.Sprintf("reason must be 1 to %d printable characters", limit)
	}
	return ""
}

// A terminal's argv need not be UTF-8, which Postgres would refuse only by its byte.
func sweepReasonRefusal(reason string) error {
	if !utf8.ValidString(reason) {
		return ErrSweepReasonNotUTF8
	}
	if !printableText(reason) {
		return ErrInvalidSweepReason
	}
	return nil
}

// The same rule for the terminal's other doors that keep a reason on an immutable row.
func terminalReason(reason string) error {
	if !utf8.ValidString(reason) {
		return errors.New("-reason is not UTF-8 text; check the terminal's encoding")
	}
	if !printableText(reason) {
		return errors.New("-reason must be 1 to 200 printable characters")
	}
	return nil
}

// The audit trail tells the terminal's operator from a console key ("operator:<key>").
func terminalOperator(name string) (string, error) {
	if name = strings.TrimSpace(name); !utf8.ValidString(name) {
		return "", errors.New("-operator is not UTF-8 text; check the terminal's encoding")
	}
	if !printableText(name) {
		return "", errors.New("-operator must be 1 to 200 printable characters")
	}
	return "cli:" + name, nil
}

type SweepPolicy struct {
	ChainAssetID       uuid.UUID
	BlockchainID       uuid.UUID
	AssetKey           string
	MinimumSweepAmount string
	RetainAmount       string
	AuditEventID       uuid.UUID
}

// Refuses anything the lane would later skip in silence. A person's own policy ends their decline of the asset.
func SetSweepPolicy(
	ctx context.Context, db *gorm.DB, request SetSweepPolicyRequest, validate SweepPolicyValidator,
) (SweepPolicy, error) {
	policy, _, err := setSweepPolicy(ctx, db, request, validate, false)
	return policy, err
}

// A default leaves alone an asset with a policy, one a person declined and a network turned off: false, nothing written.
func setSweepPolicy(
	ctx context.Context, db *gorm.DB, request SetSweepPolicyRequest, validate SweepPolicyValidator, byDefault bool,
) (SweepPolicy, bool, error) {
	if db == nil || request.ChainAssetID == uuid.Nil || validate == nil {
		return SweepPolicy{}, false, errors.New("set sweep policy requires a database and an asset")
	}
	operator, reason := strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if operator == "" {
		return SweepPolicy{}, false, errors.New("set sweep policy requires an operator and a reason")
	}
	if err := sweepReasonRefusal(reason); err != nil {
		return SweepPolicy{}, false, err
	}
	if !printableText(operator) {
		return SweepPolicy{}, false, fmt.Errorf("%w: operator must be 1 to 200 printable characters", ErrInvalidSweepPolicy)
	}

	var result SweepPolicy
	written := false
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
		// Under the asset's lock, which every policy write takes: a racing replica finds the policy and stops.
		if byDefault {
			var leftAlone bool
			if err := tx.Raw(`
				SELECT EXISTS (SELECT 1 FROM chain_sweep_policies WHERE chain_asset_id = ?)
				    OR EXISTS (SELECT 1 FROM chain_sweep_declines WHERE chain_asset_id = ?)
				    OR EXISTS (SELECT 1 FROM chain_sweep_switches WHERE blockchain_id = ? AND NOT enabled)
			`, request.ChainAssetID, request.ChainAssetID, asset.BlockchainID).Scan(&leftAlone).Error; err != nil {
				return fmt.Errorf("check the asset is the default's to write: %w", err)
			}
			if leftAlone {
				return nil
			}
		}

		// A token sweep is funded by a native leg; KEY SHARE stops a concurrent removal of the native policy.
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

		// The capability first: the policy's trigger refuses a row on an asset without it.
		if !asset.SweepEnabled {
			if err := tx.Exec(`
				UPDATE chain_asset_states
				   SET sweep_enabled = TRUE, updated_at = clock_timestamp()
				 WHERE chain_asset_id = ?
			`, request.ChainAssetID).Error; err != nil {
				return fmt.Errorf("grant the sweep capability: %w", err)
			}
		}
		// A default never overwrites: two replicas racing write one row and one audit row.
		conflict := `ON CONFLICT (chain_asset_id) DO UPDATE
			   SET minimum_sweep_amount = EXCLUDED.minimum_sweep_amount,
			       retain_amount = EXCLUDED.retain_amount,
			       created_by = EXCLUDED.created_by,
			       change_reason = EXCLUDED.change_reason`
		actorType := ""
		if byDefault {
			conflict, actorType = `ON CONFLICT (chain_asset_id) DO NOTHING`, string(models.AuditActorTypeSystem)
		}
		inserted := tx.Exec(`
			INSERT INTO chain_sweep_policies (
				chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount,
				created_by, change_reason
			) VALUES (?, ?, ?, ?, ?, ?)
			`+conflict, request.ChainAssetID, asset.BlockchainID, minimum, retain, operator, reason)
		if inserted.Error != nil {
			return fmt.Errorf("write the sweep policy: %w", inserted.Error)
		}
		if inserted.RowsAffected != 1 {
			return nil
		}
		if err := tx.Exec(`DELETE FROM chain_sweep_declines WHERE chain_asset_id = ?`,
			request.ChainAssetID).Error; err != nil {
			return fmt.Errorf("end the asset's decline: %w", err)
		}

		auditID, err := recordAuditTx(tx, auditEntry{
			ActorType:  actorType,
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
		result, written = SweepPolicy{
			ChainAssetID: request.ChainAssetID, BlockchainID: asset.BlockchainID,
			AssetKey: asset.AssetKey, MinimumSweepAmount: minimum, RetainAmount: retain,
			AuditEventID: auditID,
		}, true
		return nil
	})
	if err != nil {
		return SweepPolicy{}, false, err
	}
	return result, written, nil
}

type RemoveSweepPolicyRequest struct {
	ChainAssetID uuid.UUID
	Operator     string
	Reason       string
}

func RemoveSweepPolicy(
	ctx context.Context, db *gorm.DB, request RemoveSweepPolicyRequest,
) (uuid.UUID, error) {
	if db == nil || request.ChainAssetID == uuid.Nil {
		return uuid.Nil, errors.New("remove sweep policy requires a database and an asset")
	}
	operator, reason := strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if operator == "" {
		return uuid.Nil, errors.New("remove sweep policy requires an operator and a reason")
	}
	if err := sweepReasonRefusal(reason); err != nil {
		return uuid.Nil, err
	}
	if !printableText(operator) {
		return uuid.Nil, fmt.Errorf("%w: operator must be 1 to 200 printable characters", ErrInvalidSweepPolicy)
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
		// A person's decision: the network's default never puts the policy back.
		if err := tx.Exec(`
			INSERT INTO chain_sweep_declines (chain_asset_id, blockchain_id, declined_by, decline_reason)
			VALUES (?, ?, ?, ?)
			ON CONFLICT (chain_asset_id) DO UPDATE
			   SET declined_by = EXCLUDED.declined_by, decline_reason = EXCLUDED.decline_reason,
			       declined_at = clock_timestamp()
		`, request.ChainAssetID, policy.BlockchainID, operator, reason).Error; err != nil {
			return fmt.Errorf("record the decline: %w", err)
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
