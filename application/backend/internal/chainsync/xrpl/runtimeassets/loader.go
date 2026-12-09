// Package runtimeassets loads XRPL's allowlist: issued currencies (no fixed scale) come back from
// the shared loader as Excluded and are re-read here into (currency, issuer) bindings.
package runtimeassets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	shared "github.com/devforth/fiatless/application/backend/internal/chainsync/runtimeassets"
	chainxrpl "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const NativeDecimals = 6

const excludeReason = "xrpl_decimal amounts have no fixed scale; bound by chainsync/xrpl/runtimeassets"

type Snapshot struct {
	Revision int64
	Native   chainxrpl.Asset
	Issued   []chainxrpl.IssuedAsset
}

func (s Snapshot) Decoder() (*chainxrpl.Decoder, error) {
	if s.Revision <= 0 {
		return nil, errors.New("XRPL runtime asset snapshot has no positive revision")
	}
	return chainxrpl.NewDecoder(s.Native, s.Issued...)
}

// Admission must publish against this binding, or its load proof says nothing about the runtime.
func Binding() shared.TokenBinding {
	return shared.TokenBinding{
		Standard:      models.AssetStandardXRPLIssued,
		ExcludeReason: excludeReason,
	}
}

type issuedIdentity struct {
	Currency string `json:"currency"`
	Issuer   string `json:"issuer"`
}

func Load(ctx context.Context, db *gorm.DB, blockchainID uuid.UUID) (Snapshot, error) {
	loaded, err := shared.Load(ctx, db, blockchainID, Binding())
	if err != nil {
		return Snapshot{}, err
	}
	if loaded.Native.Decimals != NativeDecimals {
		return Snapshot{}, fmt.Errorf(
			"XRPL native asset is provisioned with %d decimals, but drops are always %d",
			loaded.Native.Decimals, NativeDecimals)
	}
	snapshot := Snapshot{
		Revision: loaded.Revision,
		Native:   chainxrpl.Asset{ChainAssetID: loaded.Native.ChainAssetID},
	}
	for _, excluded := range loaded.Excluded {
		// Any other exclusion is an asset nothing below binds.
		if excluded.Standard != models.AssetStandardXRPLIssued {
			return Snapshot{}, fmt.Errorf(
				"XRPL allowlist excludes asset %s of unsupported standard %q",
				excluded.ChainAssetID, excluded.Standard)
		}
		issued, err := loadIssuedAsset(ctx, db, blockchainID, excluded.ChainAssetID)
		if err != nil {
			return Snapshot{}, err
		}
		snapshot.Issued = append(snapshot.Issued, issued)
	}
	if _, err := snapshot.Decoder(); err != nil {
		return Snapshot{}, fmt.Errorf("build XRPL runtime decoder: %w", err)
	}
	return snapshot, nil
}

// The only check of an xrpl_issued asset's amount model; the shared loader skipped the row.
func loadIssuedAsset(
	ctx context.Context, db *gorm.DB, blockchainID, chainAssetID uuid.UUID,
) (chainxrpl.IssuedAsset, error) {
	var row models.CanonicalAsset
	result := db.WithContext(ctx).
		Where("id = ? AND blockchain_id = ?", chainAssetID, blockchainID).
		Limit(1).Find(&row)
	if result.Error != nil {
		return chainxrpl.IssuedAsset{}, fmt.Errorf(
			"load XRPL issued asset %s: %w", chainAssetID, result.Error)
	}
	if result.RowsAffected != 1 {
		return chainxrpl.IssuedAsset{}, fmt.Errorf(
			"XRPL issued asset %s is missing from blockchain %s", chainAssetID, blockchainID)
	}
	if row.AmountModel != ledger.AmountModelXRPLDecimal || row.Decimals != nil {
		return chainxrpl.IssuedAsset{}, fmt.Errorf(
			"XRPL issued asset %s must be %s with no decimals, got %q",
			chainAssetID, ledger.AmountModelXRPLDecimal, row.AmountModel)
	}
	var identity issuedIdentity
	if err := shared.DecodeIdentity(json.RawMessage(row.Identity), &identity); err != nil {
		return chainxrpl.IssuedAsset{}, fmt.Errorf(
			"XRPL issued asset %s identity is not canonical: %w", chainAssetID, err)
	}
	if key := chainxrpl.IssuedAssetKey(identity.Currency, identity.Issuer); key != row.AssetKey {
		return chainxrpl.IssuedAsset{}, fmt.Errorf(
			"XRPL issued asset %s is keyed %q but its identity spells %q",
			chainAssetID, row.AssetKey, key)
	}
	return chainxrpl.IssuedAsset{
		Currency: identity.Currency, Issuer: identity.Issuer, ChainAssetID: row.ID,
	}, nil
}
