// Package runtimeassets loads one immutable XRPL decoder configuration from
// PostgreSQL. Selecting and validating the allowlist revision is shared with
// every chain and lives in chainsync/runtimeassets; this package supplies only
// what is XRPL's own — which is, deliberately, nothing but the native asset.
//
// # The missing token binding IS the safety mechanism
//
// Every other chain hands shared.Load a TokenBinding per standard it can parse.
// XRPL hands it none, because the XRPL decoder emits XRP effects only: issued
// currencies (IOUs) live on RippleState entries whose Balance is a
// {currency,issuer,value} object on the xrpl_decimal amount model, and the
// decoder ignores those entries outright.
//
// shared.Load fails the WHOLE snapshot on any allowlisted asset whose standard
// has no binding. So the moment an operator admits an `xrpl_issued` asset, this
// loader returns "unsupported standard", Provision fails, and the scanner
// refuses to start. That is the correct outcome and the reason there is no
// stub binding here: the alternative is a running scanner that ingests every
// ledger while silently ignoring one asset's movements, which is a deposit that
// arrives on chain and never reaches the ledger.
//
// Adding IOU support therefore means adding BOTH halves in one change — the
// decoder arm that reads RippleState deltas AND the binding that keys those
// assets. A binding without a decoder arm re-opens exactly the hole this
// package closes, and it re-opens it silently.
package runtimeassets

import (
	"context"
	"errors"
	"fmt"

	shared "fiatless/internal/chainsync/runtimeassets"
	chainxrpl "fiatless/internal/chainsync/xrpl"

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

// Snapshot is the exact allowlist revision consumed by one XRPL live scanner.
// It carries no token map: see the package comment for why an XRPL snapshot
// that contained one could not exist.
type Snapshot struct {
	Revision int64
	Native   chainxrpl.Asset
}

// Decoder returns an immutable pure decoder for this snapshot.
func (s Snapshot) Decoder() (*chainxrpl.Decoder, error) {
	if s.Revision <= 0 {
		return nil, errors.New("XRPL runtime asset snapshot has no positive revision")
	}
	return chainxrpl.NewDecoder(s.Native)
}

// Load selects the newest activated immutable revision and validates every
// manifest entry against immutable chain_assets rows. It passes no token
// binding, so any non-native allowlisted asset fails the whole snapshot rather
// than being silently dropped: an asset the decoder cannot see is money the
// ledger never records.
func Load(ctx context.Context, db *gorm.DB, blockchainID uuid.UUID) (Snapshot, error) {
	loaded, err := shared.Load(ctx, db, blockchainID)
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
	if _, err := snapshot.Decoder(); err != nil {
		return Snapshot{}, fmt.Errorf("build XRPL runtime decoder: %w", err)
	}
	return snapshot, nil
}
