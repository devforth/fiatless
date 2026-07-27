package evm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	assetidentity "fiatless/internal/assets"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/historybackfill"
	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

type SQLAssetLoader struct {
	db *gorm.DB
}

func NewSQLAssetLoader(db *gorm.DB) (*SQLAssetLoader, error) {
	if db == nil {
		return nil, errors.New("EVM history asset loader requires a database")
	}
	return &SQLAssetLoader{db: db}, nil
}

type historyAssetRow struct {
	ChainAssetID      uuid.UUID            `gorm:"column:chain_asset_id"`
	AllowlistRevision int64                `gorm:"column:allowlist_revision"`
	AssetKey          string               `gorm:"column:asset_key"`
	Standard          models.AssetStandard `gorm:"column:standard"`
	AmountModel       ledger.AmountModel   `gorm:"column:amount_model"`
	Decimals          *int                 `gorm:"column:decimals"`
	Identity          datatypes.JSON       `gorm:"column:identity"`
}

func (l *SQLAssetLoader) LoadHistoryAssets(ctx context.Context, job historybackfill.Job) (AssetSnapshot, error) {
	if l == nil || l.db == nil || job.ID == uuid.Nil || job.BlockchainID == uuid.Nil || job.AllowlistRevision <= 0 {
		return AssetSnapshot{}, errors.New("invalid EVM history asset snapshot request")
	}
	var rows []historyAssetRow
	err := l.db.WithContext(ctx).Raw(`
		SELECT snapshot.chain_asset_id, snapshot.allowlist_revision,
			asset.asset_key, asset.standard, asset.amount_model,
			asset.decimals, asset.identity
		FROM history_backfill_job_assets AS snapshot
		JOIN chain_assets AS asset
		  ON asset.id = snapshot.chain_asset_id
		 AND asset.blockchain_id = snapshot.blockchain_id
		WHERE snapshot.history_backfill_job_id = ?
		  AND snapshot.blockchain_id = ?
		ORDER BY asset.asset_key, asset.id
	`, job.ID, job.BlockchainID).Scan(&rows).Error
	if err != nil {
		return AssetSnapshot{}, fmt.Errorf("load EVM history asset snapshot: %w", err)
	}
	if len(rows) == 0 {
		return AssetSnapshot{}, errors.New("EVM history job has no immutable assets")
	}

	snapshot := AssetSnapshot{Revision: job.AllowlistRevision, Tokens: make(map[string]chainevm.Asset)}
	for _, row := range rows {
		if row.ChainAssetID == uuid.Nil || row.AllowlistRevision != job.AllowlistRevision ||
			row.AmountModel != ledger.AmountModelAtomicInteger || row.Decimals == nil ||
			*row.Decimals < 0 || *row.Decimals > 255 {
			return AssetSnapshot{}, errors.New("EVM history asset row has invalid identity, revision, or decimals")
		}
		asset := chainevm.Asset{ChainAssetID: row.ChainAssetID, Decimals: uint8(*row.Decimals)}
		switch row.Standard {
		case models.AssetStandardNative:
			if row.AssetKey != "native" || snapshot.Native != nil {
				return AssetSnapshot{}, errors.New("EVM history snapshot has duplicate or invalid native asset")
			}
			var identity struct {
				Kind string `json:"kind"`
			}
			if err := decodeIdentity(json.RawMessage(row.Identity), &identity); err != nil || identity.Kind != "native" {
				return AssetSnapshot{}, errors.New("EVM native asset identity is invalid")
			}
			snapshot.Native = &asset
		case models.AssetStandardEVMERC20:
			var identity struct {
				ContractAddress string `json:"contract_address"`
			}
			if err := decodeIdentity(json.RawMessage(row.Identity), &identity); err != nil {
				return AssetSnapshot{}, errors.New("EVM token asset identity is invalid")
			}
			canonicalAsset, err := assetidentity.NewEVMERC20(identity.ContractAddress)
			if err != nil || canonicalAsset.Key().String() != row.AssetKey ||
				canonicalAsset.Standard().String() != string(row.Standard) ||
				identity.ContractAddress != strings.ToLower(identity.ContractAddress) {
				return AssetSnapshot{}, errors.New("EVM token asset identity does not match its canonical key")
			}
			contract := identity.ContractAddress
			if _, duplicate := snapshot.Tokens[contract]; duplicate {
				return AssetSnapshot{}, errors.New("EVM history snapshot has duplicate token contract")
			}
			snapshot.Tokens[contract] = asset
		default:
			return AssetSnapshot{}, fmt.Errorf("unsupported EVM history asset standard %q", row.Standard)
		}
	}
	if job.Stream == StreamTokenTx {
		// A token-only job still needs the immutable native asset scale to carry
		// the parent transaction's receipt-proven fee. The native asset is a
		// structural decoding dependency, not an extra requested deposit asset;
		// its identity is pinned by the same immutable allowlist revision.
		var nativeRows []historyAssetRow
		if err := l.db.WithContext(ctx).Raw(`
			SELECT asset.id AS chain_asset_id, revision.revision AS allowlist_revision,
				asset.asset_key, asset.standard, asset.amount_model,
				asset.decimals, asset.identity
			FROM asset_allowlist_revisions AS revision
			JOIN chain_assets AS asset
			  ON asset.blockchain_id = revision.blockchain_id
			 AND asset.standard = 'native'
			WHERE revision.blockchain_id = ?
			  AND revision.revision = ?
			  AND revision.activated_at <= CURRENT_TIMESTAMP
			  AND EXISTS (
				SELECT 1
				FROM jsonb_array_elements(revision.manifest) AS item
				WHERE item->>'asset_id' = asset.id::text
			  )
			ORDER BY asset.id
		`, job.BlockchainID, job.AllowlistRevision).Scan(&nativeRows).Error; err != nil {
			return AssetSnapshot{}, fmt.Errorf("load EVM history native fee asset: %w", err)
		}
		if len(nativeRows) != 1 {
			return AssetSnapshot{}, errors.New("EVM token history revision has no unique native fee asset")
		}
		row := nativeRows[0]
		if row.ChainAssetID == uuid.Nil || row.AllowlistRevision != job.AllowlistRevision ||
			row.AssetKey != "native" || row.Standard != models.AssetStandardNative ||
			row.AmountModel != ledger.AmountModelAtomicInteger || row.Decimals == nil ||
			*row.Decimals < 0 || *row.Decimals > 255 {
			return AssetSnapshot{}, errors.New("EVM token history native fee asset is invalid")
		}
		var identity struct {
			Kind string `json:"kind"`
		}
		if err := decodeIdentity(json.RawMessage(row.Identity), &identity); err != nil || identity.Kind != "native" {
			return AssetSnapshot{}, errors.New("EVM token history native fee identity is invalid")
		}
		native := chainevm.Asset{ChainAssetID: row.ChainAssetID, Decimals: uint8(*row.Decimals)}
		if snapshot.Native != nil && *snapshot.Native != native {
			return AssetSnapshot{}, errors.New("EVM token history native fee asset conflicts with job snapshot")
		}
		snapshot.Native = &native
	}
	return snapshot, nil
}

func decodeIdentity(raw json.RawMessage, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("asset identity contains trailing JSON")
	}
	return nil
}
