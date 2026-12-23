// Package treasurycustody keeps what each treasury holds on chain at one position, and what the ledger counts there.
package treasurycustody

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/ledger"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

const (
	SourceNode     = "node"
	SourceRecorded = "recorded"
)

var ErrInvalidReading = errors.New("invalid treasury custody reading")

// A day of Solana's slots, the one chain whose treasury is read where the node alone says: how far past the scanner's
// last position a reading may stand. protect_treasury_custody_reading holds the same number.
const MaxLead = 216_000

// BlockHash is in the family's stored spelling, or empty when the reader has none.
type Reading struct {
	BlockchainID, ChainAssetID uuid.UUID
	Position                   int64
	BlockHash                  string
	Source                     string
	TreasuryBalance            string
	// Staked at the treasury, shown apart and never in the gap; empty when unknown.
	StakedBalance string
	// The address read; set, the reading lands only while it is still the network's treasury.
	Treasury string
}

// Forward-only upsert: an older position is dropped without error, and a new reading clears the evaluation. A row
// further than MaxLead past the scanner gives way: no chain was there.
func Record(ctx context.Context, db *gorm.DB, r Reading) error {
	if db == nil || r.BlockchainID == uuid.Nil || r.ChainAssetID == uuid.Nil || r.Position < 0 ||
		(r.Source != SourceNode && r.Source != SourceRecorded) {
		return fmt.Errorf("%w: network, asset, position and source are required", ErrInvalidReading)
	}
	balance, err := ledger.ParseExactAmount(strings.TrimSpace(r.TreasuryBalance))
	if err != nil || balance.Coefficient().Sign() < 0 {
		return fmt.Errorf("%w: balance %q is not a non-negative exact amount", ErrInvalidReading, r.TreasuryBalance)
	}
	var staked *string
	if text := strings.TrimSpace(r.StakedBalance); text != "" {
		amount, err := ledger.ParseExactAmount(text)
		if err != nil || amount.Coefficient().Sign() < 0 {
			return fmt.Errorf("%w: staked %q is not a non-negative exact amount", ErrInvalidReading, r.StakedBalance)
		}
		text = amount.String()
		staked = &text
	}
	var admitted bool
	err = db.WithContext(ctx).Raw(`
		SELECT decimals IS NULL
		       OR scale(trim_scale(?::numeric)) <= decimals AND COALESCE(scale(trim_scale(?::numeric)), 0) <= decimals
		  FROM chain_assets WHERE id = ? AND blockchain_id = ?`,
		balance.String(), staked, r.ChainAssetID, r.BlockchainID).Row().Scan(&admitted)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: no asset %s on network %s", ErrInvalidReading, r.ChainAssetID, r.BlockchainID)
	}
	if err != nil {
		return fmt.Errorf("check the custody reading's asset: %w", err)
	}
	if !admitted {
		return fmt.Errorf("%w: balance %s or staked %q is finer than the asset's decimals",
			ErrInvalidReading, balance, r.StakedBalance)
	}
	// A re-bind takes the row FOR UPDATE: a reading of the old treasury waits for it, then finds none, and one that
	// landed first is the re-bind's to drop.
	if err := db.WithContext(ctx).Exec(`
		WITH bound AS (
		    SELECT 1 FROM chain_signer_bindings WHERE blockchain_id = ? AND main_address = ? FOR KEY SHARE
		)
		INSERT INTO treasury_custody (
			blockchain_id, chain_asset_id, position, block_hash, source, treasury_balance, staked_balance
		)
		SELECT ?, ?, ?, NULLIF(btrim(?), ''), ?, ?::numeric, ?::numeric
		 WHERE ? = '' OR EXISTS (SELECT 1 FROM bound)
		ON CONFLICT (blockchain_id, chain_asset_id) DO UPDATE
		   SET position = EXCLUDED.position, block_hash = EXCLUDED.block_hash, source = EXCLUDED.source,
		       treasury_balance = EXCLUDED.treasury_balance, staked_balance = EXCLUDED.staked_balance,
		       read_at = clock_timestamp()
		 WHERE EXCLUDED.position >= treasury_custody.position
		    OR treasury_custody.position - ? >= (
		       SELECT max(checkpoint.next_position) FROM chain_sync_checkpoints AS checkpoint
		        WHERE checkpoint.blockchain_id = treasury_custody.blockchain_id
		          AND checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$')`,
		r.BlockchainID, r.Treasury, r.BlockchainID, r.ChainAssetID, r.Position, r.BlockHash,
		r.Source, balance.String(), staked, r.Treasury, MaxLead).Error; err != nil {
		return fmt.Errorf("record the treasury custody reading: %w", err)
	}
	return nil
}

// How a token payout whose simulation reverted fails, before signing; a sweep item the token refuses is charged as the second.
const (
	TokenRefusesTreasury = "token_refuses_the_treasury"
	TokenRefusesTransfer = "token_refuses_the_transfer"
)

// Names the failure; treasuryRefused when the treasury's transfer to itself reverted too, which payable then reads.
// One that passed lifts the refusal instead, by LiftTransferRefusal's seen.
func TokenRefusal(
	ctx context.Context, db *gorm.DB, blockchainID, assetID uuid.UUID, treasuryRefused bool, seen time.Time,
) (code, message string, err error) {
	if treasuryRefused {
		return TokenRefusesTreasury, "the token refuses every transfer from the treasury, as under its issuer's freeze or pause",
			RecordTransferRefusal(ctx, db, blockchainID, assetID)
	}
	_, err = LiftTransferRefusal(ctx, db, blockchainID, assetID, seen)
	return TokenRefusesTransfer, "the token refuses this transfer, though the treasury may send", err
}

// How a payout the node's own dry run refuses fails, before signing (Solana, XRPL, Bitcoin).
const (
	NodeRefusesTransfer        = "node_refuses_the_transfer"
	NodeRefusesTransferMessage = "the network's node would refuse this payout, so it was not signed and paid no fee"
)

// Marks the asset unpayable until a dry run passes; the node's answer goes to the log, never to the merchant.
func NodeRefusal(
	ctx context.Context, db *gorm.DB, withdrawalID, blockchainID, assetID uuid.UUID, answer string,
) (code, message string, err error) {
	applog.L().Warn("the node refuses a payout; it fails unsigned",
		"withdrawal_id", withdrawalID, "network_id", blockchainID, "asset_id", assetID, "answer", answer)
	return NodeRefusesTransfer, NodeRefusesTransferMessage, RecordTransferRefusal(ctx, db, blockchainID, assetID)
}

// A token refusing the treasury's own transfer (its issuer's freeze or pause) pays nothing; a passing simulation clears it.
// A refusal seen again moves refused_at forward, so a sweep probe at a block from before it cannot lift the row.
func RecordTransferRefusal(ctx context.Context, db *gorm.DB, blockchainID, assetID uuid.UUID) error {
	if err := db.WithContext(ctx).Exec(`
		INSERT INTO treasury_transfer_refusals (blockchain_id, chain_asset_id) VALUES (?, ?)
		ON CONFLICT (blockchain_id, chain_asset_id) DO UPDATE
		   SET refused_at = GREATEST(treasury_transfer_refusals.refused_at, EXCLUDED.refused_at)`,
		blockchainID, assetID).Error; err != nil {
		return fmt.Errorf("record that the asset's transfers are refused: %w", err)
	}
	return nil
}

// The one way a refusal goes: only if it was recorded no later than seen, the database's clock from before the evidence
// that lifts it was read, so one recorded since stands; whether it did.
func LiftTransferRefusal(ctx context.Context, db *gorm.DB, blockchainID, assetID uuid.UUID, seen time.Time) (bool, error) {
	result := db.WithContext(ctx).Exec(`
		DELETE FROM treasury_transfer_refusals
		 WHERE blockchain_id = ? AND chain_asset_id = ? AND refused_at <= ?`, blockchainID, assetID, seen)
	if result.Error != nil {
		return false, fmt.Errorf("lift the asset's transfer refusal: %w", result.Error)
	}
	return result.RowsAffected == 1, nil
}

// Every writer of a count or of the treasury branch computes this key; it must never change.
const countLockKey = `hashtextextended('fiatless:treasury_count:' || ?::text, 0)`

// The treasury branch holds it shared while it reads the pin and posts.
func LockShared(tx *gorm.DB, blockchainID uuid.UUID) error {
	if err := tx.Exec(`SELECT pg_advisory_xact_lock_shared(`+countLockKey+`)`, blockchainID).Error; err != nil {
		return fmt.Errorf("take the treasury count lock shared: %w", err)
	}
	return nil
}

// The late work's: while a Count or a catch-up holds it, the idle tail leaves the queue for its next run.
func TryLockShared(tx *gorm.DB, blockchainID uuid.UUID) (bool, error) {
	var locked bool
	if err := tx.Raw(`SELECT pg_try_advisory_xact_lock_shared(`+countLockKey+`)`, blockchainID).
		Row().Scan(&locked); err != nil {
		return false, fmt.Errorf("try the treasury count lock shared: %w", err)
	}
	return locked, nil
}

// A Count and a catch-up hold it exclusively.
func LockExclusive(tx *gorm.DB, blockchainID uuid.UUID) error {
	if err := tx.Exec(`SELECT pg_advisory_xact_lock(`+countLockKey+`)`, blockchainID).Error; err != nil {
		return fmt.Errorf("take the treasury count lock: %w", err)
	}
	return nil
}

// The catch-up's, while another holds it: it leaves the gate to a later turn instead of waiting in the lane's run.
func TryLockExclusive(tx *gorm.DB, blockchainID uuid.UUID) (bool, error) {
	var locked bool
	if err := tx.Raw(`SELECT pg_try_advisory_xact_lock(`+countLockKey+`)`, blockchainID).Row().Scan(&locked); err != nil {
		return false, fmt.Errorf("try the treasury count lock: %w", err)
	}
	return locked, nil
}

// Waits at most wait, queued ahead of holders that ask after it, then reports the key busy; the transaction stays
// usable, at the lock_timeout it had.
func LockExclusiveWithin(tx *gorm.DB, blockchainID uuid.UUID, wait time.Duration) (bool, error) {
	var previous string
	if err := tx.Raw(`SELECT current_setting('lock_timeout')`).Row().Scan(&previous); err != nil {
		return false, fmt.Errorf("read the lock timeout: %w", err)
	}
	if err := tx.SavePoint("treasury_count_lock").Error; err != nil {
		return false, fmt.Errorf("mark the wait for the treasury count lock: %w", err)
	}
	err := tx.Exec(`SELECT set_config('lock_timeout', ?, true)`, fmt.Sprintf("%dms", max(wait.Milliseconds(), 1))).Error
	if err == nil {
		err = LockExclusive(tx, blockchainID)
	}
	if busy := new(pgconn.PgError); errors.As(err, &busy) && busy.Code == "55P03" {
		return false, tx.RollbackTo("treasury_count_lock").Error
	}
	if err != nil {
		return false, err
	}
	return true, tx.Exec(`SELECT set_config('lock_timeout', ?, true)`, previous).Error
}
