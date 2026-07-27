package tron

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"gorm.io/datatypes"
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

type historyAssetRow struct {
	ChainAssetID      uuid.UUID            `gorm:"column:chain_asset_id"`
	AllowlistRevision int64                `gorm:"column:allowlist_revision"`
	AssetKey          string               `gorm:"column:asset_key"`
	Standard          models.AssetStandard `gorm:"column:standard"`
	Identity          datatypes.JSON       `gorm:"column:identity"`
}

func (l *SQLAssetLoader) LoadHistoryAssets(
	ctx context.Context, job historybackfill.Job,
) (AssetSnapshot, error) {
	if l == nil || l.db == nil || job.ID == uuid.Nil ||
		job.BlockchainID == uuid.Nil || job.AllowlistRevision <= 0 {
		return AssetSnapshot{}, errors.New("invalid Tron history asset snapshot request")
	}
	var rows []historyAssetRow
	err := l.db.WithContext(ctx).Raw(`
		SELECT snapshot.chain_asset_id, snapshot.allowlist_revision,
		       asset.asset_key, asset.standard, asset.identity
		  FROM history_backfill_job_assets AS snapshot
		  JOIN chain_assets AS asset
		    ON asset.id = snapshot.chain_asset_id
		   AND asset.blockchain_id = snapshot.blockchain_id
		 WHERE snapshot.history_backfill_job_id = ?
		   AND snapshot.blockchain_id = ?
		 ORDER BY asset.asset_key, asset.id
	`, job.ID, job.BlockchainID).Scan(&rows).Error
	if err != nil {
		return AssetSnapshot{}, fmt.Errorf("load Tron history asset snapshot: %w", err)
	}
	if len(rows) == 0 {
		// A job with no frozen assets would walk nothing and complete, marking
		// the wallet's history synchronised without having read any. Refusing is
		// the only way that does not look like success.
		return AssetSnapshot{}, errors.New("Tron history job has no immutable assets")
	}

	snapshot := AssetSnapshot{Revision: job.AllowlistRevision}
	native := false
	for _, row := range rows {
		if row.ChainAssetID == uuid.Nil || row.AllowlistRevision != job.AllowlistRevision {
			return AssetSnapshot{}, errors.New(
				"Tron history asset row has an invalid identity or revision")
		}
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
