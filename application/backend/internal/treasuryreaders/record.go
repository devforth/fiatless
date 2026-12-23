// Package treasuryreaders reads what each treasury holds on chain and records it as custody.
package treasuryreaders

import (
	"context"
	"fmt"
	"math/big"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const interval = time.Minute

// The scanner's live stream on any family, as the custody evaluation reads it.
const liveStream = `checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'`

// Optional: a missed reading moves no money.
func task(name string, run tasks.TaskFunc) tasks.Task {
	delay := interval
	return tasks.Task{Name: name, Timeout: interval, CycleDelay: &delay, Do: run, Optional: true}
}

// While nothing moved at our addresses, a balance keeps its unpinned reading's position: custody reads the same
// there, and a Count on it never meets reading_moved. A position past treasurycustody.MaxLead is refused by name.
func Record(ctx context.Context, db *gorm.DB, reading treasurycustody.Reading) error {
	var scanned *int64
	if err := db.WithContext(ctx).Raw(`
		SELECT max(checkpoint.next_position) - 1 FROM chain_sync_checkpoints AS checkpoint
		 WHERE checkpoint.blockchain_id = ? AND `+liveStream, reading.BlockchainID).Row().Scan(&scanned); err != nil {
		return fmt.Errorf("read the scanner's last position: %w", err)
	}
	if scanned != nil && reading.Position > *scanned+treasurycustody.MaxLead {
		return fmt.Errorf("%w: the treasury read at %d, the scanner's last is %d",
			depositrecon.ErrReadingAheadOfScanner, reading.Position, *scanned)
	}
	var held []struct {
		Position  int64   `gorm:"column:position"`
		BlockHash *string `gorm:"column:block_hash"`
	}
	if err := db.WithContext(ctx).Raw(`
		SELECT custody.position, custody.block_hash
		  FROM treasury_custody AS custody
		  JOIN wallet_meta AS meta ON meta.blockchain_id = custody.blockchain_id
		  JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = custody.blockchain_id
		 WHERE custody.blockchain_id = ? AND custody.chain_asset_id = ? AND custody.source = ?
		   AND custody.position <= ? AND custody.treasury_balance = ?::numeric
		   AND custody.unsettled_reason IS DISTINCT FROM ?
		   AND NOT EXISTS (
		       SELECT 1 FROM treasury_counts AS pin
		        WHERE pin.blockchain_id = custody.blockchain_id AND pin.chain_asset_id = custody.chain_asset_id
		          AND pin.position >= custody.position)
		   AND NOT EXISTS (
		       -- The blocks since the held reading (idx_chain_events_position), not our addresses' whole history.
		       SELECT 1
		         FROM (SELECT event.id, event.blockchain_id FROM chain_events AS event
		                WHERE event.blockchain_id = custody.blockchain_id
		                  AND event.block_position > custody.position AND event.block_position <= ?
		               OFFSET 0) AS event
		        CROSS JOIN LATERAL (
		              SELECT effect.blockchain_id, effect.chain_asset_id, effect.address FROM chain_effects AS effect
		               WHERE effect.event_id = event.id
		              OFFSET 0) AS effect
		        WHERE effect.blockchain_id = event.blockchain_id AND effect.chain_asset_id = custody.chain_asset_id
		          -- Each address by key (OFFSET 0 keeps the probe from hashing every address of ours).
		          AND (EXISTS (SELECT 1 FROM wallets AS ours
		                        WHERE ours.meta_id = meta.id AND ours.address = effect.address OFFSET 0)
		               OR runtime.namespace = 'eip155' AND EXISTS (
		                   SELECT 1 FROM wallets AS ours
		                    WHERE ours.meta_id = meta.id AND lower(ours.address) = effect.address OFFSET 0)))`,
		reading.BlockchainID, reading.ChainAssetID, reading.Source, reading.Position, reading.TreasuryBalance,
		treasurycustody.ReasonReadingOrphaned, reading.Position).Scan(&held).Error; err != nil {
		return fmt.Errorf("read the treasury's held custody: %w", err)
	}
	if len(held) == 1 {
		reading.Position, reading.BlockHash = held[0].Position, ""
		if held[0].BlockHash != nil {
			reading.BlockHash = *held[0].BlockHash
		}
	}
	return treasurycustody.Record(ctx, db, reading)
}

// The treasury's native balance, in atomic units, at a position with no block hash to name.
func RecordNative(
	ctx context.Context, db *gorm.DB, networkID uuid.UUID, treasury string, position int64, atomic *big.Int,
) error {
	var native []treasuryAsset
	if err := db.WithContext(ctx).Raw(`
		SELECT id, TRUE AS native, decimals FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'`,
		networkID).Scan(&native).Error; err != nil {
		return fmt.Errorf("find the network's native asset: %w", err)
	}
	if len(native) != 1 {
		return fmt.Errorf("network %s has no native asset to record custody for", networkID)
	}
	return record(ctx, db, networkID, treasury, native[0], position, "", atomic, nil)
}

type treasuryAsset struct {
	ID     uuid.UUID `gorm:"column:id"`
	Native bool      `gorm:"column:native"`
	// The contract or mint; set on every token.
	Token    *string `gorm:"column:token"`
	Decimals uint32  `gorm:"column:decimals"`
}

// The bound treasury and its active assets: native first, then the tokens of one standard that name their key.
func loadTreasury(
	ctx context.Context, db *gorm.DB, networkID uuid.UUID, standard, tokenKey string,
) (string, []treasuryAsset, error) {
	var rows []struct {
		Treasury string    `gorm:"column:treasury"`
		ID       uuid.UUID `gorm:"column:id"`
		Native   bool      `gorm:"column:native"`
		Token    *string   `gorm:"column:token"`
		Decimals uint32    `gorm:"column:decimals"`
	}
	if err := db.WithContext(ctx).Raw(`
		SELECT bound.main_address AS treasury, asset.id, asset.standard = 'native' AS native,
		       asset.identity ->> ? AS token, asset.decimals
		  FROM chain_signer_bindings AS bound
		  JOIN chain_assets AS asset ON asset.blockchain_id = bound.blockchain_id
		 WHERE bound.blockchain_id = ? AND asset.state = 'active'
		   AND (asset.standard = 'native' OR (asset.standard = ? AND asset.identity ->> ? IS NOT NULL))
		 ORDER BY asset.standard <> 'native', asset.id`,
		tokenKey, networkID, standard, tokenKey).Scan(&rows).Error; err != nil {
		return "", nil, fmt.Errorf("load the treasury's assets: %w", err)
	}
	if len(rows) == 0 {
		return "", nil, nil
	}
	assets := make([]treasuryAsset, 0, len(rows))
	for _, row := range rows {
		assets = append(assets, treasuryAsset{ID: row.ID, Native: row.Native, Token: row.Token, Decimals: row.Decimals})
	}
	return rows[0].Treasury, assets, nil
}

// Staked is nil where the family keeps no stake.
func record(
	ctx context.Context, db *gorm.DB, networkID uuid.UUID, treasury string, asset treasuryAsset, position int64,
	blockHash string, atomic, staked *big.Int,
) error {
	balance, err := ledger.ExactAmountFromAtomic(atomic, asset.Decimals)
	if err != nil {
		return fmt.Errorf("convert the treasury balance: %w", err)
	}
	reading := treasurycustody.Reading{
		BlockchainID: networkID, ChainAssetID: asset.ID, Position: position, BlockHash: blockHash,
		Source: treasurycustody.SourceNode, TreasuryBalance: balance.String(), Treasury: treasury,
	}
	if staked != nil {
		amount, err := ledger.ExactAmountFromAtomic(staked, asset.Decimals)
		if err != nil {
			return fmt.Errorf("convert the treasury's stake: %w", err)
		}
		reading.StakedBalance = amount.String()
	}
	return Record(ctx, db, reading)
}
