// Package runtimeassets loads one immutable XRPL decoder configuration from
// PostgreSQL. Selecting and validating the allowlist revision is shared with
// every chain and lives in chainsync/runtimeassets; this package supplies what
// is XRPL's own — the native asset, and the trust-line assets whose amounts the
// shared snapshot cannot represent.
//
// # Why the issued currencies are loaded here rather than by the shared loader
//
// Every other chain's token is an integer scaled by a fixed number of decimals,
// and shared.Snapshot models exactly that: an Asset carries Decimals and nothing
// else. An XRPL issued currency has no fixed scale at all. Its on-chain value is
// a decimal with up to 16 significant digits and an exponent, which is why
// chain_assets gives it amount_model = 'xrpl_decimal' and a NULL decimals — a
// row the shared loader is right to refuse, because for every other chain a NULL
// scale would mean an asset nobody can price.
//
// So this package binds `xrpl_issued` as a QUARANTINED standard: the shared
// loader still proves each such asset matches its immutable chain_assets row and
// belongs to the activated revision, then hands it back in Snapshot.Excluded
// instead of trying to fit it into a model it does not have. This file then
// re-reads exactly those rows and builds the decoder's (currency, issuer)
// bindings from their identities.
//
// The safety property the old comment here described is unchanged, only moved:
// an allowlisted asset the decoder cannot key still fails the WHOLE snapshot, so
// Provision fails and the scanner refuses to start. A running scanner that
// ingests every ledger while silently ignoring one asset's movements is a
// deposit that arrives on chain and never reaches the ledger, and no arm below
// may produce one.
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

// NativeDecimals is XRP's scale: 1 XRP is 1_000_000 drops.
//
// It is a constant rather than a value read from the asset row because the
// decoder hardcodes it too — every XRP amount on the wire is an integer count
// of drops, and a network that disagreed would not be the XRP Ledger. Load
// asserts the provisioned row agrees, since a mis-seeded decimals column would
// otherwise scale every display amount silently while the raw integers stayed
// right.
const NativeDecimals = 6

// excludeReason is recorded on every issued asset the shared snapshot hands
// back. It says what happens next, because "excluded" on its own reads as
// "ignored" and that is the one thing it must not mean here.
const excludeReason = "xrpl_decimal amounts have no fixed scale; bound by chainsync/xrpl/runtimeassets"

// Snapshot is the exact allowlist revision consumed by one XRPL live scanner
// and its bounded-history adapter.
type Snapshot struct {
	Revision int64
	Native   chainxrpl.Asset
	// Issued is every allowlisted trust-line asset, in manifest order. Empty on a
	// deployment that has admitted none, which is the ordinary case.
	Issued []chainxrpl.IssuedAsset
}

// Decoder returns an immutable pure decoder for this snapshot.
func (s Snapshot) Decoder() (*chainxrpl.Decoder, error) {
	if s.Revision <= 0 {
		return nil, errors.New("XRPL runtime asset snapshot has no positive revision")
	}
	return chainxrpl.NewDecoder(s.Native, s.Issued...)
}

// Binding is the token binding the XRPL loader hands the shared loader, and the
// one asset admission must publish against.
//
// Admission proves the manifest it is about to make immutable actually loads,
// and it proves it with the bindings its caller passes. Handing it a DIFFERENT
// set from the runtime's would prove nothing about the runtime — so there is one
// exported binding and both sides use it.
func Binding() shared.TokenBinding {
	return shared.TokenBinding{
		Standard:      models.AssetStandardXRPLIssued,
		ExcludeReason: excludeReason,
	}
}

// issuedIdentity is chain_assets.identity for an xrpl_issued asset, exactly as
// assets.NewXRPLIssued writes it. Decoded strictly: an unknown field means the
// row is not the canonical form, and guessing at it would key the asset wrong.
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
		// The shared loader quarantines exactly one standard for this chain. Any
		// other exclusion would be an asset nothing below binds, and continuing
		// would run a scanner blind to it.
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

// loadIssuedAsset re-reads one quarantined row and turns it into a decoder
// binding.
//
// It re-checks the amount model rather than trusting the exclusion: the shared
// loader skipped that check precisely because it could not model this row, so
// this is the only place an xrpl_issued asset carrying atomic_integer — which
// would truncate every balance to a fixed scale it does not have — is caught.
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
	// The asset_key is the (currency, issuer) pair spelled once. Re-deriving it
	// and comparing is what stops an identity whose currency says one thing and
	// whose key says another from binding the decoder to the wrong asset.
	if key := chainxrpl.IssuedAssetKey(identity.Currency, identity.Issuer); key != row.AssetKey {
		return chainxrpl.IssuedAsset{}, fmt.Errorf(
			"XRPL issued asset %s is keyed %q but its identity spells %q",
			chainAssetID, row.AssetKey, key)
	}
	return chainxrpl.IssuedAsset{
		Currency: identity.Currency, Issuer: identity.Issuer, ChainAssetID: row.ID,
	}, nil
}
