package solana

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/assets"
	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
)

type SQLAssetLoader struct {
	db *gorm.DB
}

func NewSQLAssetLoader(db *gorm.DB) (*SQLAssetLoader, error) {
	if db == nil {
		return nil, errors.New("Solana history asset loader requires a database")
	}
	return &SQLAssetLoader{db: db}, nil
}

func (l *SQLAssetLoader) LoadHistoryAssets(
	ctx context.Context, job historybackfill.Job,
) (AssetSnapshot, error) {
	if l == nil {
		return AssetSnapshot{}, errors.New("Solana history asset loader is not composed")
	}
	rows, err := historybackfill.LoadHistoryAssetRows(ctx, l.db, job)
	if err != nil {
		return AssetSnapshot{}, err
	}
	// No native asset is a token-only wallet: the SOL phase still walks the address's slots.
	snapshot := AssetSnapshot{Revision: job.AllowlistRevision}
	native := false
	for _, row := range rows {
		switch row.Standard {
		case models.AssetStandardNative:
			if row.AssetKey != "native" || native {
				return AssetSnapshot{}, historybackfill.AssetSnapshotRefused("history_solana", row.ChainAssetID,
					"it is a second or misnamed native asset")
			}
			native = true
		case models.AssetStandardSolanaSPL:
			var identity struct {
				TokenProgramID string `json:"token_program_id"`
				Mint           string `json:"mint"`
			}
			if err := json.Unmarshal(row.Identity, &identity); err != nil {
				return AssetSnapshot{}, historybackfill.AssetSnapshotRefused("history_solana", row.ChainAssetID,
					"its identity names no readable mint")
			}
			// Round-tripped, not trusted: a key/program/mint mismatch would send discovery to the wrong token account.
			canonicalAsset, err := assets.NewSolanaFungible(identity.TokenProgramID, identity.Mint)
			if err != nil {
				return AssetSnapshot{}, historybackfill.AssetSnapshotRefused("history_solana", row.ChainAssetID,
					"its token program or mint is not valid")
			}
			if canonicalAsset.Key().String() != row.AssetKey {
				return AssetSnapshot{}, historybackfill.AssetSnapshotRefused("history_solana", row.ChainAssetID,
					"its asset key does not match its mint")
			}
			// The same normalisation the decoder's allowlist uses.
			mint, err := chainsolana.NormalizeAddress(identity.Mint)
			if err != nil || mint != identity.Mint {
				return AssetSnapshot{}, historybackfill.AssetSnapshotRefused("history_solana", row.ChainAssetID,
					"its mint is not in canonical base58 form")
			}
			snapshot.Mints = append(snapshot.Mints, mint)
		default:
			// Token-2022 lands here: confidential transfers are unobservable, so history would record zero as truth.
			return AssetSnapshot{}, historybackfill.AssetSnapshotRefused("history_solana", row.ChainAssetID,
				fmt.Sprintf("standard %s is not one Solana history reads", row.Standard))
		}
	}
	return snapshot, nil
}

var _ AssetLoader = (*SQLAssetLoader)(nil)
