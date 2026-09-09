package repositories

import (
	"context"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type WalletRepository interface {
	GetWalletByMetadataIDAndAddress(ctx context.Context, metadataID uuid.UUID, address string) (*models.Wallet, error)
	GetWalletByID(ctx context.Context, id uuid.UUID) (*models.Wallet, error)
	GetWalletsByMetadataID(ctx context.Context, metadataID uuid.UUID) ([]*models.Wallet, error)
	CreateWallet(ctx context.Context, wallet *models.Wallet) error
}

type SQLWalletRepository struct {
	db *gorm.DB
}

func NewSQLWalletRepository(db *gorm.DB) WalletRepository {
	return &SQLWalletRepository{
		db: db,
	}
}

func (r *SQLWalletRepository) GetWalletByID(ctx context.Context, id uuid.UUID) (*models.Wallet, error) {
	var wallet models.Wallet
	if err := r.db.WithContext(ctx).Where("id = ?", id).First(&wallet).Error; err != nil {
		return nil, wrap("get wallet by id", err)
	}
	return &wallet, nil
}

func (r *SQLWalletRepository) GetWalletsByMetadataID(ctx context.Context, metadataID uuid.UUID) ([]*models.Wallet, error) {
	var wallets []*models.Wallet
	if err := r.db.WithContext(ctx).Where("meta_id = ?", metadataID).Find(&wallets).Error; err != nil {
		return nil, wrap("get wallets by metadata id", err)
	}
	return wallets, nil
}

func (r *SQLWalletRepository) GetWalletByMetadataIDAndAddress(ctx context.Context, metadataID uuid.UUID, address string) (*models.Wallet, error) {
	var wallet models.Wallet
	if err := r.db.WithContext(ctx).
		Where("meta_id = ? AND address = ?", metadataID, address).
		First(&wallet).Error; err != nil {
		return nil, wrap("get wallet by metadata id and address", err)
	}
	return &wallet, nil
}

func (r *SQLWalletRepository) CreateWallet(ctx context.Context, wallet *models.Wallet) error {
	return wrap("create wallet", r.db.WithContext(ctx).Create(wallet).Error)
}
