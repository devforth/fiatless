// Package runtimeconfig loads the immutable, startup-time configuration for
// one canonical EVM runtime. It deliberately combines the asset revision and
// active confirmation policy in one repeatable-read transaction so a scanner
// can never start from a mixed configuration snapshot.
package runtimeconfig

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"fiatless/internal/chainsync/evm/runtimeassets"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// PolicySnapshot is the immutable policy version selected by the network's
// current policy head when the runtime starts.
type PolicySnapshot struct {
	ID                        uuid.UUID
	Version                   int64
	Mode                      models.ConfirmationPolicyMode
	RequiredConfirmationCount *int64
	TargetPhase               *models.ConfirmationPhase
}

// RequireSafeTag reports whether startup and every live head observation must
// prove support for the standard EVM safe tag.
func (p PolicySnapshot) RequireSafeTag() bool {
	return p.Mode == models.ConfirmationPolicyModeSafeTag
}

// RequireFinalizedTag reports whether startup and every live head observation
// must prove support for the standard EVM finalized tag.
func (p PolicySnapshot) RequireFinalizedTag() bool {
	return p.Mode == models.ConfirmationPolicyModeFinalizedTag
}

// Snapshot is the complete immutable runtime input for one EVM network.
type Snapshot struct {
	Assets runtimeassets.Snapshot
	Policy PolicySnapshot
}

type policyRow struct {
	ID                        uuid.UUID                     `gorm:"column:id"`
	Version                   int64                         `gorm:"column:version"`
	Mode                      models.ConfirmationPolicyMode `gorm:"column:mode"`
	RequiredConfirmationCount *int64                        `gorm:"column:required_confirmation_count"`
	TargetPhase               *models.ConfirmationPhase     `gorm:"column:target_phase"`
}

// LoadEVMRuntimeSnapshot fails closed unless the network has both a currently
// activated immutable allowlist revision and a currently activated EVM-native
// confirmation policy. Solana commitment and XRPL validated policies are
// rejected even if a corrupt or manually altered database associates them
// with an EVM network.
func LoadEVMRuntimeSnapshot(ctx context.Context, db *gorm.DB, blockchainID uuid.UUID) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	if db == nil || blockchainID == uuid.Nil {
		return Snapshot{}, errors.New("EVM runtime configuration requires a database and blockchain ID")
	}

	var snapshot Snapshot
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		assets, err := runtimeassets.Load(ctx, tx, blockchainID)
		if err != nil {
			return err
		}
		policy, err := loadActivePolicy(tx, blockchainID)
		if err != nil {
			return err
		}
		snapshot = Snapshot{Assets: assets, Policy: policy}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return Snapshot{}, fmt.Errorf("load EVM runtime configuration for %s: %w", blockchainID, err)
	}
	return snapshot, nil
}

func loadActivePolicy(tx *gorm.DB, blockchainID uuid.UUID) (PolicySnapshot, error) {
	var row policyRow
	result := tx.Raw(`
		SELECT policy.id,
		       policy.version,
		       policy.mode,
		       policy.required_confirmation_count,
		       policy.target_phase
		  FROM confirmation_policy_heads AS head
		  JOIN confirmation_policies AS policy
		    ON policy.id = head.policy_id
		   AND policy.version = head.policy_version
		   AND policy.blockchain_id = head.blockchain_id
		 WHERE head.blockchain_id = ?
		   AND head.activated_at <= CURRENT_TIMESTAMP
		   AND policy.activated_at <= CURRENT_TIMESTAMP
		 FOR SHARE OF head, policy
	`, blockchainID).Scan(&row)
	if result.Error != nil {
		return PolicySnapshot{}, fmt.Errorf("load active EVM confirmation policy: %w", result.Error)
	}
	if result.RowsAffected != 1 || row.ID == uuid.Nil || row.Version <= 0 {
		return PolicySnapshot{}, errors.New("EVM runtime has no currently active confirmation policy")
	}

	policy := PolicySnapshot{
		ID: row.ID, Version: row.Version, Mode: row.Mode,
		RequiredConfirmationCount: cloneInt64(row.RequiredConfirmationCount),
		TargetPhase:               clonePhase(row.TargetPhase),
	}
	if err := validatePolicy(policy); err != nil {
		return PolicySnapshot{}, err
	}
	return policy, nil
}

func validatePolicy(policy PolicySnapshot) error {
	switch policy.Mode {
	case models.ConfirmationPolicyModeCount:
		if policy.RequiredConfirmationCount == nil || *policy.RequiredConfirmationCount <= 0 || policy.TargetPhase != nil {
			return errors.New("EVM count confirmation policy is invalid")
		}
	case models.ConfirmationPolicyModeSafeTag:
		if policy.RequiredConfirmationCount != nil || policy.TargetPhase == nil || *policy.TargetPhase != models.ConfirmationPhaseSafe {
			return errors.New("EVM safe-tag confirmation policy is invalid")
		}
	case models.ConfirmationPolicyModeFinalizedTag:
		if policy.RequiredConfirmationCount != nil || policy.TargetPhase == nil || *policy.TargetPhase != models.ConfirmationPhaseFinalized {
			return errors.New("EVM finalized-tag confirmation policy is invalid")
		}
	default:
		return fmt.Errorf("EVM runtime does not support confirmation policy mode %q", policy.Mode)
	}
	return nil
}

func cloneInt64(value *int64) *int64 {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func clonePhase(value *models.ConfirmationPhase) *models.ConfirmationPhase {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}
