package runtimeassets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	assetidentity "github.com/devforth/fiatless/application/backend/internal/assets"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	shared "github.com/devforth/fiatless/application/backend/internal/chainsync/runtimeassets"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type Snapshot struct {
	Revision int64
	Native   chainevm.Asset
	Tokens   map[string]chainevm.Asset
}

func (s Snapshot) Decoder() (*chainevm.Decoder, error) {
	if s.Revision <= 0 {
		return nil, errors.New("EVM runtime asset snapshot has no positive revision")
	}
	return chainevm.NewDecoder(s.Native, s.Tokens)
}

// An unknown token standard fails closed.
func Load(ctx context.Context, db *gorm.DB, blockchainID uuid.UUID) (Snapshot, error) {
	loaded, err := shared.Load(ctx, db, blockchainID, erc20Binding())
	if err != nil {
		return Snapshot{}, err
	}
	native, tokens := shared.Assets[chainevm.Asset](loaded)
	snapshot := Snapshot{Revision: loaded.Revision, Native: native, Tokens: tokens}
	if _, err := snapshot.Decoder(); err != nil {
		return Snapshot{}, fmt.Errorf("build EVM runtime decoder: %w", err)
	}
	return snapshot, nil
}

// Admission must key assets by the rule the loader finds them with (lowercase contract).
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
