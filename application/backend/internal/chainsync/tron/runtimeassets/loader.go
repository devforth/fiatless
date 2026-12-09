package runtimeassets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	assetidentity "github.com/devforth/fiatless/application/backend/internal/assets"
	shared "github.com/devforth/fiatless/application/backend/internal/chainsync/runtimeassets"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type Snapshot struct {
	Revision int64
	Native   chaintron.Asset
	Tokens   map[string]chaintron.Asset
}

func (s Snapshot) Decoder() (*chaintron.Decoder, error) {
	if s.Revision <= 0 {
		return nil, errors.New("Tron runtime asset snapshot has no positive revision")
	}
	return chaintron.NewDecoder(s.Native, s.Tokens)
}

// An unsupported token standard fails closed.
func Load(ctx context.Context, db *gorm.DB, blockchainID uuid.UUID) (Snapshot, error) {
	loaded, err := shared.Load(ctx, db, blockchainID, trc20Binding())
	if err != nil {
		return Snapshot{}, err
	}
	native, tokens := shared.Assets[chaintron.Asset](loaded)
	snapshot := Snapshot{Revision: loaded.Revision, Native: native, Tokens: tokens}
	if _, err := snapshot.Decoder(); err != nil {
		return Snapshot{}, fmt.Errorf("build Tron runtime decoder: %w", err)
	}
	return snapshot, nil
}

// Admission must key assets by the rule the loader finds them with.
func Binding() shared.TokenBinding { return trc20Binding() }

// Keyed by base58check contract, as the decoder normalises logs; never case-folded.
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
