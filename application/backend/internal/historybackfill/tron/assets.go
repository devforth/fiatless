package tron

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"gorm.io/gorm"

	"fiatless/internal/assets"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
)

// SQLAssetLoader reads the assets frozen with the job, never the live
// allowlist.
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
		return nil, errors.New("Tron history asset loader requires a database")
	}
	return &SQLAssetLoader{db: db}, nil
}

func (l *SQLAssetLoader) LoadHistoryAssets(
	ctx context.Context, job historybackfill.Job,
) (AssetSnapshot, error) {
	if l == nil {
		return AssetSnapshot{}, errors.New("Tron history asset loader is not composed")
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
					"Tron history snapshot has a duplicate or invalid native asset")
			}
			native = true
		case models.AssetStandardTronTRC20:
			var identity struct {
				ContractAddress string `json:"contract_address"`
			}
			if err := json.Unmarshal(row.Identity, &identity); err != nil {
				return AssetSnapshot{}, errors.New("Tron token asset identity is invalid")
			}
			// Round-tripped through the canonical constructor rather than trusted
			// as stored. base58check is case significant and carries a checksum;
			// a contract that does not re-derive to its own asset key would send
			// discovery to an address that is not the one the allowlist admitted.
			canonicalAsset, err := assets.NewTronTRC20(identity.ContractAddress)
			if err != nil {
				return AssetSnapshot{}, fmt.Errorf("Tron token asset identity is invalid: %w", err)
			}
			if canonicalAsset.Key().String() != row.AssetKey {
				return AssetSnapshot{}, fmt.Errorf(
					"Tron token asset key %q does not match its contract identity", row.AssetKey)
			}
			snapshot.Contracts = append(snapshot.Contracts, identity.ContractAddress)
		default:
			return AssetSnapshot{}, fmt.Errorf(
				"Tron history snapshot carries unsupported standard %q", row.Standard)
		}
	}
	if !native {
		// The native asset is what the TRX discovery phase imports against. A
		// snapshot without it would walk only tokens and silently miss every TRX
		// deposit.
		return AssetSnapshot{}, errors.New("Tron history snapshot has no native asset")
	}
	return snapshot, nil
}
