// Package runtimeassets loads one immutable Solana decoder configuration from
// PostgreSQL: the SPL token binding and the concrete decoder over the shared
// chainsync/runtimeassets loader.
package runtimeassets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	assetidentity "fiatless/internal/assets"
	shared "fiatless/internal/chainsync/runtimeassets"
	chainsolana "fiatless/internal/chainsync/solana"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Snapshot is the exact allowlist revision consumed by one Solana live scanner.
// Tokens is keyed by MINT, which is what the decoder matches a token balance on.
type Snapshot struct {
	Revision int64
	Native   chainsolana.Asset
	Tokens   map[string]chainsolana.Asset
	// Excluded names the allowlisted assets this snapshot does not decode:
	// every Token-2022 mint.
	Excluded []shared.ExcludedAsset
}

// Decoder returns an immutable pure decoder for this snapshot.
func (s Snapshot) Decoder() (*chainsolana.Decoder, error) {
	if s.Revision <= 0 {
		return nil, errors.New("Solana runtime asset snapshot has no positive revision")
	}
	return chainsolana.NewDecoder(s.Native, s.Tokens)
}

// Load selects the newest activated revision and validates every manifest
// entry against its chain_assets row. Token-2022 is quarantined rather than
// decoded: its confidential-transfer extension moves balances the
// pre/postTokenBalances do not report, so the decoder would read such a
// transfer as zero movement. The mint is named in Excluded rather than
// refusing the whole snapshot, which would take SOL down with it.
func Load(ctx context.Context, db *gorm.DB, blockchainID uuid.UUID) (Snapshot, error) {
	loaded, err := shared.Load(ctx, db, blockchainID, splBinding(), token2022Quarantine())
	if err != nil {
		return Snapshot{}, err
	}
	snapshot := Snapshot{
		Revision: loaded.Revision,
		Native: chainsolana.Asset{
			ChainAssetID: loaded.Native.ChainAssetID, Decimals: loaded.Native.Decimals,
		},
		Tokens:   make(map[string]chainsolana.Asset, len(loaded.Tokens)),
		Excluded: loaded.Excluded,
	}
	for mint, asset := range loaded.Tokens {
		snapshot.Tokens[mint] = chainsolana.Asset{
			ChainAssetID: asset.ChainAssetID, Decimals: asset.Decimals,
		}
	}
	if _, err := snapshot.Decoder(); err != nil {
		return Snapshot{}, fmt.Errorf("build Solana runtime decoder: %w", err)
	}
	return snapshot, nil
}

// Token2022ExcludeReason is the recorded reason every quarantined Token-2022
// asset carries.
const Token2022ExcludeReason = "token_2022_confidential_transfers_unobservable"

func token2022Quarantine() shared.TokenBinding {
	return shared.TokenBinding{
		Standard:      models.AssetStandardSolanaToken2022,
		ExcludeReason: Token2022ExcludeReason,
	}
}

// Binding exposes this chain's SPL key derivation to asset admission, so an
// admitted asset is keyed by the rule the runtime loader finds it with.
func Binding() shared.TokenBinding { return splBinding() }

// splBinding keys the decoder's allowlist on the MINT ALONE: the stored
// asset_key is "solana:<token program>:<mint>", but meta.preTokenBalances
// reports a mint and never a program, and a program-qualified key would never
// be looked up, silently dropping every deposit of that token. The stored
// identity is proved to round-trip through assetidentity.NewSolanaFungible
// rather than trusted.
func splBinding() shared.TokenBinding {
	return shared.TokenBinding{
		Standard: models.AssetStandardSolanaSPL,
		Key: func(identity json.RawMessage, assetKey string) (string, error) {
			var stored struct {
				TokenProgramID string `json:"token_program_id"`
				Mint           string `json:"mint"`
			}
			if err := shared.DecodeIdentity(identity, &stored); err != nil {
				return "", err
			}
			canonical, err := assetidentity.NewSolanaFungible(stored.TokenProgramID, stored.Mint)
			if err != nil {
				return "", err
			}
			// The standard check rejects a Token-2022 mint filed under SPL.
			if canonical.Key().String() != assetKey ||
				canonical.Standard().String() != string(models.AssetStandardSolanaSPL) {
				return "", errors.New("stored identity is not the canonical SPL form")
			}
			// The key must match the decoder's own normalised spelling.
			normalized, err := chainsolana.NormalizeAddress(stored.Mint)
			if err != nil {
				return "", err
			}
			if normalized != stored.Mint {
				return "", errors.New("stored SPL mint is not in canonical base58 form")
			}
			return normalized, nil
		},
	}
}
