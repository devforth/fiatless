package tron

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/assets"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
)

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
	// No native asset is a token-only wallet (assets [usdt]): the TRX phase still walks the address's blocks.
	snapshot := AssetSnapshot{Revision: job.AllowlistRevision}
	native := false
	for _, row := range rows {
		switch row.Standard {
		case models.AssetStandardNative:
			if row.AssetKey != "native" || native {
				return AssetSnapshot{}, historybackfill.AssetSnapshotRefused("history_tron", row.ChainAssetID,
					"it is a second or misnamed native asset")
			}
			native = true
		case models.AssetStandardTronTRC20:
			var identity struct {
				ContractAddress string `json:"contract_address"`
			}
			if err := json.Unmarshal(row.Identity, &identity); err != nil {
				return AssetSnapshot{}, historybackfill.AssetSnapshotRefused("history_tron", row.ChainAssetID,
					"its identity names no readable contract address")
			}
			// Round-tripped, not trusted: a contract that does not re-derive to its key would misdirect discovery.
			canonicalAsset, err := assets.NewTronTRC20(identity.ContractAddress)
			if err != nil {
				return AssetSnapshot{}, historybackfill.AssetSnapshotRefused("history_tron", row.ChainAssetID,
					"its contract is not a valid Tron address")
			}
			if canonicalAsset.Key().String() != row.AssetKey {
				return AssetSnapshot{}, historybackfill.AssetSnapshotRefused("history_tron", row.ChainAssetID,
					"its asset key does not match its contract")
			}
			snapshot.Contracts = append(snapshot.Contracts, identity.ContractAddress)
		default:
			return AssetSnapshot{}, historybackfill.AssetSnapshotRefused("history_tron", row.ChainAssetID,
				fmt.Sprintf("standard %s is not one Tron history reads", row.Standard))
		}
	}
	return snapshot, nil
}
