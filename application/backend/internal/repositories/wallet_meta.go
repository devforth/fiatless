package repositories

import (
	"context"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type WalletMetaRepository interface {
	GetWalletMetaByBlockchainIDAndWalletAddress(ctx context.Context, blockchainID uuid.UUID, walletAddress string) (*models.WalletMeta, error)
	// GetWalletMetaByBlockchainID returns the chain's custody root whatever its
	// main wallet is. Looking up by chain AND address cannot see a row written
	// under a different seed, which is exactly the row a rotation must not walk
	// past.
	GetWalletMetaByBlockchainID(ctx context.Context, blockchainID uuid.UUID) (*models.WalletMeta, error)
	CreateWalletMeta(ctx context.Context, walletMeta *models.WalletMeta) error
	// IncrementLastIndex atomically increments last_index for the matching
	// wallet meta row and returns the new value. It is safe under concurrent
	// callers: the increment happens in a single UPDATE ... RETURNING, so two
	// simultaneous requests can never receive the same index.
	IncrementLastIndex(ctx context.Context, blockchainID uuid.UUID, walletAddress string) (uint32, error)
}

type SQLWalletMetaRepository struct {
	db *gorm.DB
}

func NewSQLWalletMetaRepository(db *gorm.DB) WalletMetaRepository {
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
