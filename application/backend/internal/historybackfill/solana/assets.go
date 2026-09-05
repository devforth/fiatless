package solana

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"gorm.io/gorm"

	"fiatless/internal/assets"
	chainsolana "fiatless/internal/chainsync/solana"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
)

// SQLAssetLoader reads the assets frozen with the job, never the live
// allowlist: an asset admitted mid-import must not widen a walk whose
// boundary was frozen for the older revision.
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
	snapshot := AssetSnapshot{Revision: job.AllowlistRevision}
	native := false
	for _, row := range rows {
		switch row.Standard {
		case models.AssetStandardNative:
			if row.AssetKey != "native" || native {
				return AssetSnapshot{}, errors.New(
					"Solana history snapshot has a duplicate or invalid native asset")
			}
			native = true
		case models.AssetStandardSolanaSPL:
			var identity struct {
				TokenProgramID string `json:"token_program_id"`
				Mint           string `json:"mint"`
			}
			if err := json.Unmarshal(row.Identity, &identity); err != nil {
				return AssetSnapshot{}, errors.New("Solana token asset identity is invalid")
			}
			// Round-tripped through the canonical constructor rather than trusted:
			// a row whose key, program and mint disagree would send discovery to
			// the wrong token account.
			canonicalAsset, err := assets.NewSolanaFungible(identity.TokenProgramID, identity.Mint)
			if err != nil {
				return AssetSnapshot{}, fmt.Errorf("Solana token asset identity is invalid: %w", err)
			}
			if canonicalAsset.Key().String() != row.AssetKey {
				return AssetSnapshot{}, fmt.Errorf(
					"Solana token asset key %q does not match its mint identity", row.AssetKey)
			}
			// The same normalisation the decoder's allowlist uses.
			mint, err := chainsolana.NormalizeAddress(identity.Mint)
			if err != nil {
				return AssetSnapshot{}, fmt.Errorf("Solana token mint is invalid: %w", err)
			}
			if mint != identity.Mint {
				return AssetSnapshot{}, errors.New("stored Solana mint is not in canonical base58 form")
			}
			snapshot.Mints = append(snapshot.Mints, mint)
		default:
			// Token-2022 lands here: its confidential transfers are unobservable,
			// and importing history for one would record zero movement as truth.
			return AssetSnapshot{}, fmt.Errorf(
				"Solana history snapshot carries unsupported standard %q", row.Standard)
		}
	}
	if !native {
		return AssetSnapshot{}, errors.New("Solana history snapshot has no native asset")
	}
	return snapshot, nil
}

var _ AssetLoader = (*SQLAssetLoader)(nil)
