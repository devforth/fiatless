package historybackfill

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
)

// FrozenBoundary is the checkpoint identity frozen inside the wallet-allocation
// transaction. History imports at or below Position; live owns Position+1 on.
type FrozenBoundary struct {
	Position          int64     `json:"position"`
	BlockHash         string    `json:"block_hash"`
	CheckpointID      uuid.UUID `json:"checkpoint_id"`
	CheckpointVersion int64     `json:"checkpoint_version"`
	CheckpointStream  string    `json:"checkpoint_stream"`
}

// ParseBoundary refuses anything it does not fully recognise. A field that
// silently decoded to its zero value would move the boundary: Position 0 read
// from a misspelled key means "import nothing", which looks exactly like a
// wallet with no history. stream is the live checkpoint stream the boundary
// must have been frozen by — another chain's carries a position from a
// different height space.
func ParseBoundary(raw json.RawMessage, stream string) (FrozenBoundary, error) {
	var boundary FrozenBoundary
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&boundary); err != nil {
		return FrozenBoundary{}, fmt.Errorf("decode frozen boundary: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return FrozenBoundary{}, errors.New("frozen boundary contains trailing JSON")
	}
	if boundary.Position < 0 || boundary.CheckpointID == uuid.Nil ||
		boundary.CheckpointVersion <= 0 {
		return FrozenBoundary{}, errors.New("frozen boundary identity is invalid")
	}
	if boundary.CheckpointStream != stream {
		return FrozenBoundary{}, fmt.Errorf(
			"frozen boundary belongs to stream %q, not %q", boundary.CheckpointStream, stream)
	}
	if strings.TrimSpace(boundary.BlockHash) == "" {
		return FrozenBoundary{}, errors.New("frozen boundary has no block hash")
	}
	return boundary, nil
}

// NewBatch wraps imported transactions in the envelope the canonical writer
// commits. Source is `indexer` and Finality `provisional`: history never
// promotes anything to confirmed, the confirmation worker owns that transition
// for imported and live rows alike.
func NewBatch(
	job Job, boundary FrozenBoundary, transactions []canonical.Transaction, observedAt time.Time,
) (canonical.Batch, error) {
	if observedAt.IsZero() {
		return canonical.Batch{}, errors.New("history observation time is missing")
	}
	metadata, err := json.Marshal(struct {
		Stream         string `json:"stream"`
		FrozenPosition int64  `json:"frozen_position"`
	}{Stream: job.Stream, FrozenPosition: boundary.Position})
	if err != nil {
		return canonical.Batch{}, err
	}
	return canonical.Batch{
		BlockchainID: job.BlockchainID, AllowlistRevision: job.AllowlistRevision,
		Source: models.ChainEventSourceIndexer, Provider: job.Provider,
		Status: models.ChainEventStatusObserved, Finality: models.ChainFinalityProvisional,
		ObservedAt: observedAt.UTC(), ObservationMeta: metadata, Transactions: transactions,
	}, nil
}

// TouchesAddress reports whether any decoded effect names this wallet.
// Compared EXACTLY: base58 and bech32 addresses are case significant, and a
// folded comparison matches nothing — a funded wallet's history would import
// as empty with no error.
func TouchesAddress(decoded scan.DecodedTransaction, address string) bool {
	for _, event := range decoded.Events {
		for _, effect := range event.Effects {
			if effect.Address == address {
				return true
			}
		}
	}
	return false
}

// HistoryAssetRow is one asset frozen with a job at activation.
type HistoryAssetRow struct {
	ChainAssetID      uuid.UUID            `gorm:"column:chain_asset_id"`
	AllowlistRevision int64                `gorm:"column:allowlist_revision"`
	AssetKey          string               `gorm:"column:asset_key"`
	Standard          models.AssetStandard `gorm:"column:standard"`
	AmountModel       ledger.AmountModel   `gorm:"column:amount_model"`
	Decimals          *int                 `gorm:"column:decimals"`
	Identity          datatypes.JSON       `gorm:"column:identity"`
}

// LoadHistoryAssetRows reads the assets frozen with the job, never the live
// allowlist: an asset admitted mid-import must not widen what the job walks
// against a boundary frozen for the older revision. An empty snapshot is
// refused because a job walking nothing completes and marks the wallet
// synchronised having read no history.
func LoadHistoryAssetRows(ctx context.Context, db *gorm.DB, job Job) ([]HistoryAssetRow, error) {
	if db == nil || job.ID == uuid.Nil || job.BlockchainID == uuid.Nil || job.AllowlistRevision <= 0 {
		return nil, errors.New("invalid history asset snapshot request")
	}
	var rows []HistoryAssetRow
	err := db.WithContext(ctx).Raw(`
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
		return nil, fmt.Errorf("load history asset snapshot: %w", err)
	}
	if len(rows) == 0 {
		return nil, errors.New("history job has no immutable assets")
	}
	for _, row := range rows {
		if row.ChainAssetID == uuid.Nil || row.AllowlistRevision != job.AllowlistRevision {
			return nil, errors.New("history asset row has an invalid identity or revision")
		}
	}
	return rows, nil
}
