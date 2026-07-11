package repositories

import (
	"context"
	"errors"
	"time"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// WalletSyncCursorRepository persists wallet history sync progress
// (internal/walletsync): one row per (provider, stream, blockchain, wallet
// address, token contract), keyed by uq_wallet_sync_cursors_stream.
type WalletSyncCursorRepository interface {
	// GetOrCreate returns the cursor row matching cur's key fields (provider,
	// stream, blockchain_id, wallet_address, token_contract), inserting it
	// first when missing. Non-key fields of cur are used only on insert.
	GetOrCreate(ctx context.Context, cur *models.WalletSyncCursor) (*models.WalletSyncCursor, error)
	// SaveProgress persists cur's position fields and backfill marker, stamps
	// last_synced_at and clears last_error. cur's LastSyncedAt is updated in
	// place so the caller sees what was written.
	SaveProgress(ctx context.Context, cur *models.WalletSyncCursor) error
	// RecordError stores the failure on the cursor without touching the
	// position fields or last_synced_at, so a stuck stream stays visibly
	// stuck at its last good position.
	RecordError(ctx context.Context, id uuid.UUID, message string) error
	// ListByBlockchain returns every cursor of one blockchain, newest-updated
	// first (status/introspection use).
	ListByBlockchain(ctx context.Context, blockchainID uuid.UUID) ([]models.WalletSyncCursor, error)
}

type SQLWalletSyncCursorRepository struct {
	db *gorm.DB
}

func NewSQLWalletSyncCursorRepository(db *gorm.DB) WalletSyncCursorRepository {
	return &SQLWalletSyncCursorRepository{db: db}
}

func (r *SQLWalletSyncCursorRepository) find(ctx context.Context, cur *models.WalletSyncCursor) (*models.WalletSyncCursor, error) {
	var out models.WalletSyncCursor
	// IS NOT DISTINCT FROM makes the NULL token_contract of native streams
	// compare equal, matching the COALESCE in the unique index.
	err := r.db.WithContext(ctx).
		Where("provider = ? AND stream = ? AND blockchain_id = ? AND wallet_address = ? AND token_contract IS NOT DISTINCT FROM ?",
			cur.Provider, cur.Stream, cur.BlockchainID, cur.WalletAddress, cur.TokenContract).
		First(&out).Error
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (r *SQLWalletSyncCursorRepository) GetOrCreate(ctx context.Context, cur *models.WalletSyncCursor) (*models.WalletSyncCursor, error) {
	existing, err := r.find(ctx, cur)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, wrap("get wallet sync cursor", err)
	}

	// A concurrent creator loses to the unique index and falls through to the
	// re-fetch, so both callers end up with the same row.
	toInsert := *cur
	toInsert.ID = uuid.New()
	if err := r.db.WithContext(ctx).Omit(clause.Associations).
		Clauses(clause.OnConflict{DoNothing: true}).
		Create(&toInsert).Error; err != nil {
		return nil, wrap("create wallet sync cursor", err)
	}

	created, err := r.find(ctx, cur)
	if err != nil {
		return nil, wrap("get wallet sync cursor after create", err)
	}
	return created, nil
}

func (r *SQLWalletSyncCursorRepository) SaveProgress(ctx context.Context, cur *models.WalletSyncCursor) error {
	now := time.Now()
	cur.LastSyncedAt = &now
	cur.LastError = nil
	err := r.db.WithContext(ctx).Model(&models.WalletSyncCursor{}).
		Where("id = ?", cur.ID).
		Updates(map[string]any{
			"last_block_number":     cur.LastBlockNumber,
			"last_block_timestamp":  cur.LastBlockTimestamp,
			"last_tx_id":            cur.LastTxID,
			"last_page_token":       cur.LastPageToken,
			"backfill_completed_at": cur.BackfillCompletedAt,
			"last_synced_at":        cur.LastSyncedAt,
			"last_error":            nil,
			"updated_at":            now,
		}).Error
	return wrap("save wallet sync cursor", err)
}

func (r *SQLWalletSyncCursorRepository) RecordError(ctx context.Context, id uuid.UUID, message string) error {
	err := r.db.WithContext(ctx).Model(&models.WalletSyncCursor{}).
		Where("id = ?", id).
		Updates(map[string]any{
			"last_error": message,
			"updated_at": time.Now(),
		}).Error
	return wrap("record wallet sync cursor error", err)
}

func (r *SQLWalletSyncCursorRepository) ListByBlockchain(ctx context.Context, blockchainID uuid.UUID) ([]models.WalletSyncCursor, error) {
	var out []models.WalletSyncCursor
	err := r.db.WithContext(ctx).
		Where("blockchain_id = ?", blockchainID).
		Order("updated_at DESC").
		Find(&out).Error
	if err != nil {
		return nil, wrap("list wallet sync cursors", err)
	}
	return out, nil
}
