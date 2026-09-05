// Package runtimeassets loads one immutable Tron decoder configuration from
// PostgreSQL: the TRC-20 token binding and the concrete decoder over the
// shared chainsync/runtimeassets loader.
package runtimeassets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	assetidentity "fiatless/internal/assets"
	shared "fiatless/internal/chainsync/runtimeassets"
	chaintron "fiatless/internal/chainsync/tron"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Snapshot is the exact allowlist revision consumed by one Tron live scanner.
type Snapshot struct {
	Revision int64
	Native   chaintron.Asset
	Tokens   map[string]chaintron.Asset
}

// Decoder returns an immutable pure decoder for this snapshot.
func (s Snapshot) Decoder() (*chaintron.Decoder, error) {
	if s.Revision <= 0 {
		return nil, errors.New("Tron runtime asset snapshot has no positive revision")
	}
	return chaintron.NewDecoder(s.Native, s.Tokens)
}

// Load selects the newest activated revision and validates every manifest
// entry against its chain_assets row; an unsupported standard fails closed.
func Load(ctx context.Context, db *gorm.DB, blockchainID uuid.UUID) (Snapshot, error) {
	loaded, err := shared.Load(ctx, db, blockchainID, trc20Binding())
	if err != nil {
		return Snapshot{}, err
	}
	snapshot := Snapshot{
		Revision: loaded.Revision,
		Native: chaintron.Asset{
			ChainAssetID: loaded.Native.ChainAssetID, Decimals: loaded.Native.Decimals,
		},
		Tokens: make(map[string]chaintron.Asset, len(loaded.Tokens)),
	}
	for contract, asset := range loaded.Tokens {
		snapshot.Tokens[contract] = chaintron.Asset{
			ChainAssetID: asset.ChainAssetID, Decimals: asset.Decimals,
		}
	}
	if _, err := snapshot.Decoder(); err != nil {
		return Snapshot{}, fmt.Errorf("build Tron runtime decoder: %w", err)
	}
	return snapshot, nil
}

// Binding exposes this chain's TRC-20 key derivation to asset admission, so an
// admitted asset is keyed by the rule the runtime loader finds it with.
func Binding() shared.TokenBinding { return trc20Binding() }

// trc20Binding keys TRC-20 assets by their base58check contract address, the
// form the decoder normalises every log's contract to; never case-folded.
func trc20Binding() shared.TokenBinding {
	return shared.TokenBinding{
		Standard: models.AssetStandardTronTRC20,
		Key: func(identity json.RawMessage, assetKey string) (string, error) {
			var stored struct {
				ContractAddress string `json:"contract_address"`
			}
			if err := shared.DecodeIdentity(identity, &stored); err != nil {
				return "", err
			}
			canonical, err := assetidentity.NewTronTRC20(stored.ContractAddress)
			if err != nil {
				return "", err
			}
			if canonical.Key().String() != assetKey ||
				canonical.Standard().String() != string(models.AssetStandardTronTRC20) {
				return "", errors.New("stored identity is not the canonical TRC-20 form")
			}
			// The key must match the decoder's own normalised spelling.
			normalized, err := chaintron.NormalizeAddress(stored.ContractAddress)
			if err != nil {
				return "", err
			}
			if normalized != stored.ContractAddress {
				return "", errors.New("stored TRC-20 contract is not in canonical base58check form")
			}
			return normalized, nil
		},
	}
}
