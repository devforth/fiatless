package runtimeassets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	assetidentity "github.com/devforth/fiatless/application/backend/internal/assets"
	shared "github.com/devforth/fiatless/application/backend/internal/chainsync/runtimeassets"
	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Tokens is keyed by mint, which is what the decoder matches token balances on.
type Snapshot struct {
	Revision int64
	Native   chainsolana.Asset
	Tokens   map[string]chainsolana.Asset
	// Every Token-2022 mint.
	Excluded []shared.ExcludedAsset
}

func (s Snapshot) Decoder() (*chainsolana.Decoder, error) {
	if s.Revision <= 0 {
		return nil, errors.New("Solana runtime asset snapshot has no positive revision")
	}
	return chainsolana.NewDecoder(s.Native, s.Tokens)
}

// Token-2022 is quarantined: confidential transfers move balances pre/postTokenBalances never
// report. Excluding, not refusing, keeps SOL decoding.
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

const Token2022ExcludeReason = "token_2022_confidential_transfers_unobservable"

func token2022Quarantine() shared.TokenBinding {
	return shared.TokenBinding{
		Standard:      models.AssetStandardSolanaToken2022,
		ExcludeReason: Token2022ExcludeReason,
	}
}

// Admission must key assets by the rule the loader finds them with.
func Binding() shared.TokenBinding { return splBinding() }

// The mint alone: token balances report a mint, never a program, so a qualified key never matches.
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
