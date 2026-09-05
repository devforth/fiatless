// Package runtimeassets loads one immutable XRPL decoder configuration from
// PostgreSQL. The shared chainsync/runtimeassets loader selects and validates
// the revision; this package adds what is XRPL's own.
//
// An issued currency has no fixed scale (amount_model 'xrpl_decimal', NULL
// decimals), which the shared Snapshot cannot model, so the shared loader
// quarantines the xrpl_issued standard into Snapshot.Excluded and this file
// re-reads those rows into (currency, issuer) bindings. An allowlisted asset
// the decoder cannot key fails the whole snapshot: a scanner that silently
// ignored one asset would lose its deposits.
package runtimeassets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	shared "fiatless/internal/chainsync/runtimeassets"
	chainxrpl "fiatless/internal/chainsync/xrpl"
	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// NativeDecimals is XRP's scale: 1 XRP is 1_000_000 drops. Load asserts the
// provisioned row agrees.
const NativeDecimals = 6

// excludeReason is recorded on every issued asset the shared snapshot hands
// back; "excluded" must not read as "ignored".
const excludeReason = "xrpl_decimal amounts have no fixed scale; bound by chainsync/xrpl/runtimeassets"

// Snapshot is the exact allowlist revision consumed by one XRPL live scanner
// and its bounded-history adapter.
type Snapshot struct {
	Revision int64
	Native   chainxrpl.Asset
	// Issued is every allowlisted trust-line asset, in manifest order.
	Issued []chainxrpl.IssuedAsset
}

// Decoder returns an immutable pure decoder for this snapshot.
func (s Snapshot) Decoder() (*chainxrpl.Decoder, error) {
	if s.Revision <= 0 {
		return nil, errors.New("XRPL runtime asset snapshot has no positive revision")
	}
	return chainxrpl.NewDecoder(s.Native, s.Issued...)
}

// Binding is the token binding the XRPL loader hands the shared loader. Asset
// admission must publish against the same one, or its proof that the manifest
// loads says nothing about the runtime.
func Binding() shared.TokenBinding {
	return shared.TokenBinding{
		Standard:      models.AssetStandardXRPLIssued,
		ExcludeReason: excludeReason,
	}
}

// issuedIdentity is chain_assets.identity for an xrpl_issued asset, as
// assets.NewXRPLIssued writes it; decoded strictly.
type issuedIdentity struct {
	Currency string `json:"currency"`
	Issuer   string `json:"issuer"`
}

// Load selects the newest activated immutable revision and validates every
// manifest entry against immutable chain_assets rows.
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

// loadIssuedAsset re-reads one quarantined row into a decoder binding. It is
// the only place the amount model of an xrpl_issued asset is checked: the
// shared loader skipped it because it could not model the row.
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
	// An identity whose key disagrees with its fields would bind the wrong asset.
	if key := chainxrpl.IssuedAssetKey(identity.Currency, identity.Issuer); key != row.AssetKey {
		return chainxrpl.IssuedAsset{}, fmt.Errorf(
			"XRPL issued asset %s is keyed %q but its identity spells %q",
			chainAssetID, row.AssetKey, key)
	}
	return chainxrpl.IssuedAsset{
		Currency: identity.Currency, Issuer: identity.Issuer, ChainAssetID: row.ID,
	}, nil
}
