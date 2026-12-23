// Package runtimeconfig loads an EVM runtime's assets and policy in one repeatable-read snapshot.
package runtimeconfig

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeassets"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type Snapshot struct {
	Assets runtimeassets.Snapshot
	Policy canonical.PolicySnapshot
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

func loadActivePolicy(tx *gorm.DB, blockchainID uuid.UUID) (canonical.PolicySnapshot, error) {
	policy, err := canonical.LoadActivePolicy(tx, blockchainID)
	if err != nil {
		return canonical.PolicySnapshot{}, fmt.Errorf("load active EVM confirmation policy: %w", err)
	}
	if policy.ID == uuid.Nil || policy.Version <= 0 {
		return canonical.PolicySnapshot{}, errors.New("EVM runtime has no currently active confirmation policy")
	}
	if policy.RequiredConfirmationCount == nil || *policy.RequiredConfirmationCount <= 0 {
		return canonical.PolicySnapshot{}, errors.New("EVM count confirmation policy is invalid")
	}
	return policy, nil
}
