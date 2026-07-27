package chains

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"

	"fiatless/internal/chainsync/evm/runtimeassets"
	"fiatless/internal/models"

	"gorm.io/gorm"
)

const dynamicEVMV1NativeDecimals = 18

// validateDynamicNativeDecimals proves that every dynamic EVM network uses one
// atomic-unit definition across its startup metadata, compatibility token row,
// and active canonical asset revision. The comparison runs in one read-only,
// repeatable-read transaction so startup cannot admit a mixed database view.
func (c *evmChain) validateDynamicNativeDecimals(ctx context.Context) error {
	if len(c.dynamicRuntime) == 0 {
		return nil
	}
	if c.deps.DB == nil {
		return errors.New("dynamic EVM native-decimal validation requires a database")
	}

	chainIDs := make([]int64, 0, len(c.dynamicRuntime))
	for chainID := range c.dynamicRuntime {
		chainIDs = append(chainIDs, chainID)
	}
	sort.Slice(chainIDs, func(i, j int) bool { return chainIDs[i] < chainIDs[j] })

	return c.deps.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, chainID := range chainIDs {
			runtime := c.dynamicRuntime[chainID]
			if runtime.nativeDecimals != dynamicEVMV1NativeDecimals {
				return fmt.Errorf(
					"dynamic EVM blockchain %s metadata native decimals = %d; v1 requires %d",
					runtime.blockchainID, runtime.nativeDecimals, dynamicEVMV1NativeDecimals,
				)
			}

			var nativeTokens []models.Token
			if err := tx.
				Where("blockchain_id = ? AND type = ?", runtime.blockchainID, models.TokenTypeNative).
				Order("id").
				Find(&nativeTokens).Error; err != nil {
				return fmt.Errorf("load dynamic EVM blockchain %s legacy native token: %w", runtime.blockchainID, err)
			}
			if len(nativeTokens) != 1 {
				return fmt.Errorf(
					"dynamic EVM blockchain %s has %d legacy native tokens; exactly one is required",
					runtime.blockchainID, len(nativeTokens),
				)
			}
			if nativeTokens[0].Decimals != runtime.nativeDecimals {
				return fmt.Errorf(
					"dynamic EVM blockchain %s native decimals disagree: metadata=%d legacy_token=%d",
					runtime.blockchainID, runtime.nativeDecimals, nativeTokens[0].Decimals,
				)
			}

			assets, err := runtimeassets.Load(ctx, tx, runtime.blockchainID)
			if err != nil {
				return fmt.Errorf("load dynamic EVM blockchain %s active canonical assets: %w", runtime.blockchainID, err)
			}
			if canonicalDecimals := int(assets.Native.Decimals); canonicalDecimals != runtime.nativeDecimals {
				return fmt.Errorf(
					"dynamic EVM blockchain %s native decimals disagree: metadata=%d legacy_token=%d canonical_asset=%d",
					runtime.blockchainID, runtime.nativeDecimals, nativeTokens[0].Decimals, canonicalDecimals,
				)
			}
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
}
