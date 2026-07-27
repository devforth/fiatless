// Package runtimeassets loads one immutable EVM decoder configuration from
// PostgreSQL. Selecting and validating the allowlist revision is shared with
// every chain and lives in chainsync/runtimeassets; this package supplies only
// what is EVM's own — the ERC-20 token binding and the concrete decoder.
package runtimeassets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	assetidentity "fiatless/internal/assets"
	chainevm "fiatless/internal/chainsync/evm"
	shared "fiatless/internal/chainsync/runtimeassets"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Snapshot is the exact allowlist revision consumed by one live scanner and its
// bounded-history adapters.
type Snapshot struct {
	Revision int64
	Native   chainevm.Asset
	Tokens   map[string]chainevm.Asset
}

// Decoder returns an immutable pure decoder for this snapshot.
func (s Snapshot) Decoder() (*chainevm.Decoder, error) {
	if s.Revision <= 0 {
		return nil, errors.New("EVM runtime asset snapshot has no positive revision")
	}
	return chainevm.NewDecoder(s.Native, s.Tokens)
}

// Load selects the newest activated immutable revision and validates every
// manifest entry against immutable chain_assets rows. Unknown standards fail
// closed instead of being silently omitted from live parsing.
func Load(ctx context.Context, db *gorm.DB, blockchainID uuid.UUID) (Snapshot, error) {
	loaded, err := shared.Load(ctx, db, blockchainID, erc20Binding())
	if err != nil {
		return Snapshot{}, err
	}
	snapshot := Snapshot{
		Revision: loaded.Revision,
		Native:   chainevm.Asset{ChainAssetID: loaded.Native.ChainAssetID, Decimals: loaded.Native.Decimals},
		Tokens:   make(map[string]chainevm.Asset, len(loaded.Tokens)),
	}
	for contract, asset := range loaded.Tokens {
		snapshot.Tokens[contract] = chainevm.Asset{
			ChainAssetID: asset.ChainAssetID, Decimals: asset.Decimals,
		}
	}
	if _, err := snapshot.Decoder(); err != nil {
		return Snapshot{}, fmt.Errorf("build EVM runtime decoder: %w", err)
	}
	return snapshot, nil
}

// erc20Binding keys ERC-20 assets by their lowercase contract address, which is
// what the EVM decoder matches receipt logs against.
// Binding exposes this chain's ERC-20 key derivation to the asset
// admission entrypoint, so an admitted asset is keyed by exactly the
// same rule the runtime loader uses to find it.
func Binding() shared.TokenBinding { return erc20Binding() }

func erc20Binding() shared.TokenBinding {
	return shared.TokenBinding{
		Standard: models.AssetStandardEVMERC20,
		Key: func(identity json.RawMessage, assetKey string) (string, error) {
			var stored struct {
				ContractAddress string `json:"contract_address"`
			}
			if err := shared.DecodeIdentity(identity, &stored); err != nil {
				return "", err
			}
			canonical, err := assetidentity.NewEVMERC20(stored.ContractAddress)
			if err != nil {
				return "", err
			}
			if canonical.Key().String() != assetKey ||
				canonical.Standard().String() != string(models.AssetStandardEVMERC20) ||
				stored.ContractAddress != strings.ToLower(stored.ContractAddress) {
				return "", errors.New("stored identity is not the canonical ERC-20 form")
			}
			return stored.ContractAddress, nil
		},
	}
}
