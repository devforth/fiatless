// Package runtimeconfig loads an EVM runtime's assets and policy in one repeatable-read snapshot.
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

type PolicySnapshot struct {
	ID                        uuid.UUID
	Version                   int64
	Mode                      models.ConfirmationPolicyMode
	RequiredConfirmationCount *int64
}

type Snapshot struct {
	Assets runtimeassets.Snapshot
	Policy PolicySnapshot
}

type policyRow struct {
	ID                        uuid.UUID                     `gorm:"column:id"`
	Version                   int64                         `gorm:"column:version"`
	Mode                      models.ConfirmationPolicyMode `gorm:"column:mode"`
	RequiredConfirmationCount *int64                        `gorm:"column:required_confirmation_count"`
}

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
		       policy.required_confirmation_count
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
	}
	if policy.Mode != models.ConfirmationPolicyModeCount {
		return PolicySnapshot{}, fmt.Errorf("EVM runtime does not support confirmation policy mode %q", policy.Mode)
	}
	if policy.RequiredConfirmationCount == nil || *policy.RequiredConfirmationCount <= 0 {
		return PolicySnapshot{}, errors.New("EVM count confirmation policy is invalid")
	}
	return policy, nil
}

func cloneInt64(value *int64) *int64 {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}
