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

// SQLAssetLoader reads the assets frozen with the job, never the live allowlist.
//
// history_backfill_job_assets is written inside the wallet-allocation
// transaction and never changes afterwards. Reading the live allowlist instead
// would let an asset admitted mid-import silently widen what this job walks —
// and the job's boundary was frozen against the older revision, so the extra
// asset's history would be imported against the wrong ceiling.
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
			// Round-tripped through the canonical constructor rather than trusted
			// as stored. The stored asset_key is program-qualified while discovery
			// needs the mint alone, so a row whose key, program and mint disagree
			// would send discovery to a token account that is not the one the
			// allowlist admitted.
			canonicalAsset, err := assets.NewSolanaFungible(identity.TokenProgramID, identity.Mint)
			if err != nil {
				return AssetSnapshot{}, fmt.Errorf("Solana token asset identity is invalid: %w", err)
			}
			if canonicalAsset.Key().String() != row.AssetKey {
				return AssetSnapshot{}, fmt.Errorf(
					"Solana token asset key %q does not match its mint identity", row.AssetKey)
			}
			// base58 is case significant and carries no checksum, so the mint is
			// put through the same normalisation the decoder's allowlist uses. A
			// mint in any other spelling matches no token balance the node reports.
			mint, err := chainsolana.NormalizeAddress(identity.Mint)
			if err != nil {
				return AssetSnapshot{}, fmt.Errorf("Solana token mint is invalid: %w", err)
			}
			if mint != identity.Mint {
				return AssetSnapshot{}, errors.New("stored Solana mint is not in canonical base58 form")
			}
			snapshot.Mints = append(snapshot.Mints, mint)
		default:
			// Token-2022 lands here deliberately. Its confidential-transfer
			// extension moves balances the decoder cannot observe, so the runtime
			// allowlist quarantines those mints; importing history for one would
			// record a zero movement as the truth.
			return AssetSnapshot{}, fmt.Errorf(
				"Solana history snapshot carries unsupported standard %q", row.Standard)
		}
	}
	if !native {
		// The native asset is what the SOL discovery phase imports against. A
		// snapshot without it would walk only tokens and silently miss every SOL
		// deposit.
		return AssetSnapshot{}, errors.New("Solana history snapshot has no native asset")
	}
	return snapshot, nil
}

var _ AssetLoader = (*SQLAssetLoader)(nil)
