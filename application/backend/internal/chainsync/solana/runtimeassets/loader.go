// Package runtimeassets loads one immutable Solana decoder configuration from
// PostgreSQL. Selecting and validating the allowlist revision is shared with
// every chain and lives in chainsync/runtimeassets; this package supplies only
// what is Solana's own — the SPL token binding and the concrete decoder.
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
	// Excluded names the allowlisted assets this snapshot deliberately does not
	// decode — today, every Token-2022 mint. Callers that ignore it read a
	// quarantined asset as one the revision never listed.
	Excluded []shared.ExcludedAsset
}

// Decoder returns an immutable pure decoder for this snapshot.
func (s Snapshot) Decoder() (*chainsolana.Decoder, error) {
	if s.Revision <= 0 {
		return nil, errors.New("Solana runtime asset snapshot has no positive revision")
	}
	return chainsolana.NewDecoder(s.Native, s.Tokens)
}

// Load selects the newest activated immutable revision and validates every
// manifest entry against immutable chain_assets rows. An unsupported standard
// fails the whole snapshot rather than being silently dropped: an asset the
// decoder cannot see is money the ledger never records.
//
// Token-2022 is the one exception, and it is quarantined rather than decoded.
// Its confidential-transfer extension moves balances that
// meta.preTokenBalances/postTokenBalances do not report, so this decoder would
// read such a transfer as zero movement — the silent failure. Refusing it is
// right; refusing the WHOLE SNAPSHOT for it was not, because that takes SOL and
// every SPL token on the network down with it, and the asset that caused it is
// inert anyway (admission leaves an asset pending with deposit and withdraw
// disabled). So the mint is excluded and NAMED in Excluded, and binding it for
// real stays a deliberate later step that needs per-mint evidence that the
// extension is absent.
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
// asset carries. Exported so an operator surface can match on it rather than on
// the sentence.
const Token2022ExcludeReason = "token_2022_confidential_transfers_unobservable"

func token2022Quarantine() shared.TokenBinding {
	return shared.TokenBinding{
		Standard:      models.AssetStandardSolanaToken2022,
		ExcludeReason: Token2022ExcludeReason,
	}
}

// splBinding bridges two different spellings of one asset.
//
// The stored canonical asset_key is "solana:<token program>:<mint>", because a
// mint is only unique within the program that owns it. The DECODER, however,
// keys its allowlist on the MINT ALONE: meta.preTokenBalances reports a mint and
// never a program, so a program-qualified key is one the decoder would never
// look up. Returning the wrong spelling here fails in the silent direction — an
// admitted SPL token is simply never decoded, with no error, no event and no
// ledger row.
//
// So the mint is extracted, but the stored identity is proved to round-trip to
// the canonical form first rather than trusted: that is what catches a row whose
// asset_key, program or mint were written by anything other than
// assetidentity.NewSolanaFungible.
//
// Solana addresses are case-sensitive base58, so unlike ERC-20 there is no
// lowercase normalisation to assert — folding one would produce a different,
// unreachable mint.
// Binding exposes this chain's SPL key derivation to the asset
// admission entrypoint, so an admitted asset is keyed by exactly the
// same rule the runtime loader uses to find it.
func Binding() shared.TokenBinding { return splBinding() }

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
			// The standard check is what rejects a Token-2022 mint filed under the
			// SPL standard: the identity's program decides the standard, and a row
			// where the two disagree describes an asset that does not exist.
			if canonical.Key().String() != assetKey ||
				canonical.Standard().String() != string(models.AssetStandardSolanaSPL) {
				return "", errors.New("stored identity is not the canonical SPL form")
			}
			// The decoder matches token balances against its own normalised
			// spelling, so the key must go through the same normalisation rather
			// than trust the stored string.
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
