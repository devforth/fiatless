// Package runtimeassets loads one immutable Bitcoin decoder configuration from
// PostgreSQL. Bitcoin has no token standard, so shared.Load is called with no
// bindings and any non-native asset in the allowlist fails the snapshot
// closed rather than being silently skipped.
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

// nativeDecimals is BTC's scale; Load asserts the seeded asset row agrees.
const nativeDecimals = 8

// Snapshot is the exact allowlist revision consumed by one Bitcoin live scanner.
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
