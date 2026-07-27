// Package runtimeassets loads one immutable Tron decoder configuration from
// PostgreSQL. Selecting and validating the allowlist revision is shared with
// every chain and lives in chainsync/runtimeassets; this package supplies only
// what is Tron's own — the TRC-20 token binding and the concrete decoder.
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

// Load selects the newest activated immutable revision and validates every
// manifest entry against immutable chain_assets rows. An unsupported standard
// fails the whole snapshot rather than being silently dropped: an asset the
// decoder cannot see is money the ledger never records.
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

// trc20Binding keys TRC-20 assets by their base58check contract address, which
// is the form the Tron decoder normalises every log's contract to.
//
// Tron addresses are case-sensitive, so unlike ERC-20 there is no lowercase
// normalisation to assert here — case-folding one would produce a different,
// unreachable address.
// Binding exposes this chain's TRC-20 key derivation to the asset
// admission entrypoint, so an admitted asset is keyed by exactly the
// same rule the runtime loader uses to find it.
func Binding() shared.TokenBinding { return trc20Binding() }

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
			// The decoder matches logs against its own normalised spelling, so
			// the key must go through the same normalisation rather than trust
			// the stored string.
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
