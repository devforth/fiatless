// Package runtimeassets loads XRPL's allowlist; any non-native asset fails the snapshot closed.
package runtimeassets

import (
	"context"
	"errors"
	"fmt"

	shared "github.com/devforth/fiatless/application/backend/internal/chainsync/runtimeassets"
	chainxrpl "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const NativeDecimals = 6

type Snapshot struct {
	Revision int64
	Native   chainxrpl.Asset
}

func (s Snapshot) Decoder() (*chainxrpl.Decoder, error) {
	if s.Revision <= 0 {
		return nil, errors.New("XRPL runtime asset snapshot has no positive revision")
	}
	return chainxrpl.NewDecoder(s.Native)
}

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
