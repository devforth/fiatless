// Package runtimeassets loads one immutable Bitcoin decoder configuration from
// PostgreSQL. Selecting and validating the allowlist revision is shared with
// every chain and lives in chainsync/runtimeassets; this package supplies only
// what is Bitcoin's own — which is, deliberately, nothing but the native coin.
//
// # Why there are no token bindings
//
// Bitcoin has no token standard. There is no contract, no mint and no issued
// asset a canonical decoder could read from a block, so shared.Load is called
// with NO bindings at all. That is not an omission to be filled in later: it
// makes any non-native asset in the allowlist fail the whole snapshot closed
// with "unsupported standard" instead of being silently skipped. An asset the
// decoder cannot see is money the ledger never records, and on this chain there
// is no decoder that could ever be taught to see one — so the only safe answer
// is to refuse to start.
package runtimeassets

import (
	"context"
	"errors"
	"fmt"

	chainbitcoin "fiatless/internal/chainsync/bitcoin"
	shared "fiatless/internal/chainsync/runtimeassets"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// nativeDecimals is BTC's scale: 1 BTC is 10^8 satoshis. The decoder hardcodes
// the same number because a network that disagreed would not be Bitcoin, and
// the runtime seeds it into the canonical asset row. Asserting it here closes
// the loop between those two copies: if they ever drift, startup fails loudly
// instead of every amount being ingested at the wrong scale.
const nativeDecimals = 8

// Snapshot is the exact allowlist revision consumed by one Bitcoin live
// scanner. It carries no token map, for the reason in the package comment.
type Snapshot struct {
	Revision int64
	Native   chainbitcoin.Asset
}

// Decoder returns an immutable pure decoder for this snapshot.
func (s Snapshot) Decoder() (*chainbitcoin.Decoder, error) {
	if s.Revision <= 0 {
		return nil, errors.New("Bitcoin runtime asset snapshot has no positive revision")
	}
	return chainbitcoin.NewDecoder(s.Native)
}

// Load selects the newest activated immutable revision and validates every
// manifest entry against immutable chain_assets rows.
func Load(ctx context.Context, db *gorm.DB, blockchainID uuid.UUID) (Snapshot, error) {
	loaded, err := shared.Load(ctx, db, blockchainID)
	if err != nil {
		return Snapshot{}, err
	}
	if loaded.Native.Decimals != nativeDecimals {
		return Snapshot{}, fmt.Errorf(
			"Bitcoin canonical native asset has %d decimals, want %d",
			loaded.Native.Decimals, nativeDecimals)
	}
	snapshot := Snapshot{
		Revision: loaded.Revision,
		Native:   chainbitcoin.Asset{ChainAssetID: loaded.Native.ChainAssetID},
	}
	if _, err := snapshot.Decoder(); err != nil {
		return Snapshot{}, fmt.Errorf("build Bitcoin runtime decoder: %w", err)
	}
	return snapshot, nil
}
