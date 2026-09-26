package chains

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	evmruntime "fiatless/internal/chainsync/evm/runtime"
	"fiatless/internal/chainsync/evm/runtimeassets"
	"fiatless/internal/models"

	"gorm.io/gorm"
)

const dynamicEVMV1NativeDecimals = 18

var errNoEVMNetworkRemains = errors.New(
	"no EVM network remains to compose; each one left out is reported with its reason")

// After the testnet seed, which creates the canonical asset; a disagreement leaves out only its network.
func (c *evmChain) validateDynamicNativeDecimals(
	ctx context.Context, networks []evmruntime.Network,
) ([]evmruntime.Network, error) {
	kept := make([]evmruntime.Network, 0, len(networks))
	for _, network := range networks {
		runtime, dynamic := c.dynamicRuntime[network.ChainID]
		if !dynamic {
			kept = append(kept, network)
			continue
		}
		if c.deps.DB == nil {
			return nil, errors.New("dynamic EVM native-decimal validation requires a database")
		}
		if err := c.checkDynamicNativeDecimals(ctx, runtime); err != nil {
			c.dropNetwork(network.ChainID, err)
			continue
		}
		kept = append(kept, network)
	}
	if len(kept) == 0 {
		return nil, errNoEVMNetworkRemains
	}
	return kept, nil
}

func (c *evmChain) checkDynamicNativeDecimals(ctx context.Context, runtime dynamicEVMRuntime) error {
	if runtime.nativeDecimals != dynamicEVMV1NativeDecimals {
		return fmt.Errorf(
			"dynamic EVM blockchain %s metadata native decimals = %d; v1 requires %d",
			runtime.blockchainID, runtime.nativeDecimals, dynamicEVMV1NativeDecimals,
		)
	}
	return c.deps.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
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
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
}
