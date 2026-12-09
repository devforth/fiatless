// Package runtimeassets loads Bitcoin's allowlist; any non-native asset fails the snapshot closed.
package runtimeassets

import (
	"context"
	"errors"
	"fmt"

	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	shared "github.com/devforth/fiatless/application/backend/internal/chainsync/runtimeassets"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const nativeDecimals = 8

type Snapshot struct {
	Revision int64
	Native   chainbitcoin.Asset
}

func (s Snapshot) Decoder() (*chainbitcoin.Decoder, error) {
	if s.Revision <= 0 {
		return nil, errors.New("Bitcoin runtime asset snapshot has no positive revision")
	}
	return chainbitcoin.NewDecoder(s.Native)
}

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
