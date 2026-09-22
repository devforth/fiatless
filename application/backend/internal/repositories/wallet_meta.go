package repositories

import (
	"context"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type SQLWalletMetaRepository struct {
	db *gorm.DB
}

func NewSQLWalletMetaRepository(db *gorm.DB) *SQLWalletMetaRepository {
	return &SQLWalletMetaRepository{
		db: db,
	}
}

func (r *SQLWalletMetaRepository) GetWalletMetaByBlockchainIDAndWalletAddress(ctx context.Context, blockchainID uuid.UUID, walletAddress string) (*models.WalletMeta, error) {
	var walletMeta models.WalletMeta
	if err := r.db.WithContext(ctx).Where("blockchain_id = ? AND main_wallet = ?", blockchainID, walletAddress).First(&walletMeta).Error; err != nil {
		return nil, wrap("get wallet meta", err)
	}
	return &walletMeta, nil
}

// By chain only: a rotation must see a row written under another seed.
func (r *SQLWalletMetaRepository) GetWalletMetaByBlockchainID(ctx context.Context, blockchainID uuid.UUID) (*models.WalletMeta, error) {
	var walletMeta models.WalletMeta
	if err := r.db.WithContext(ctx).Where("blockchain_id = ?", blockchainID).First(&walletMeta).Error; err != nil {
		return nil, wrap("get wallet meta by blockchain", err)
	}
	return &walletMeta, nil
}

func (r *SQLWalletMetaRepository) CreateWalletMeta(ctx context.Context, walletMeta *models.WalletMeta) error {
	return wrap("create wallet meta", r.db.WithContext(ctx).Create(walletMeta).Error)
}

// A single UPDATE ... RETURNING, so concurrent callers never get the same index.
func (r *SQLWalletMetaRepository) IncrementLastIndex(ctx context.Context, blockchainID uuid.UUID, walletAddress string) (uint32, error) {
	var walletMeta models.WalletMeta
	result := r.db.WithContext(ctx).
		Model(&walletMeta).
		Clauses(clause.Returning{Columns: []clause.Column{{Name: "last_index"}}}).
		Where("blockchain_id = ? AND main_wallet = ?", blockchainID, walletAddress).
		Update("last_index", gorm.Expr("last_index + 1"))
	if result.Error != nil {
		return 0, wrap("increment last index", result.Error)
	}
	if result.RowsAffected == 0 {
		return 0, wrap("increment last index", gorm.ErrRecordNotFound)
	}
	return walletMeta.LastIndex, nil
}
