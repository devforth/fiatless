package repositories

import (
	"context"
	"fiatless/internal/models"
	"fiatless/pkg/utils/set"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

type WalletRepository interface {
	GetWalletByAddress(ctx context.Context, address string) (*models.Wallet, error)
	GetWalletByID(ctx context.Context, id uuid.UUID) (*models.Wallet, error)
	GetWalletsByMetadataID(ctx context.Context, metadataID uuid.UUID) ([]*models.Wallet, error)
	CreateWallet(ctx context.Context, wallet *models.Wallet) error
	UpdateWallet(ctx context.Context, wallet *models.Wallet) error
	DeleteWallet(ctx context.Context, wallet *models.Wallet) error
	Balance(ctx context.Context, address string, tokenID uuid.UUID) (*decimal.Decimal, error)
}

type SQLWalletRepository struct {
	db *gorm.DB
}

func NewSQLWalletRepository(db *gorm.DB) WalletRepository {
	return &SQLWalletRepository{
		db: db,
	}
}

func GetAddressesAs[T comparable](r *SQLWalletRepository, ctx context.Context, metadataID uuid.UUID, parse func(string) (T, error)) (*set.Set[T], error) {
	var addresses []string
	if err := r.db.
		WithContext(ctx).
		Model(&models.Wallet{}).
		Where("meta_id = ?", metadataID).
		Distinct("address").
		Pluck("address", &addresses).Error; err != nil {
		return nil, wrap("get wallet addresses", err)
	}

	s := set.NewSet[T]()
	if len(addresses) == 0 {
		return s, nil
	}

	parsed := make([]T, 0, len(addresses))
	for _, a := range addresses {
		v, err := parse(a)
		if err != nil {
			return nil, err
		}
		parsed = append(parsed, v)
	}

	s.AddMulti(parsed...)
	return s, nil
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

func (r *SQLWalletRepository) GetWalletByAddress(ctx context.Context, address string) (*models.Wallet, error) {
	var wallet models.Wallet
	if err := r.db.WithContext(ctx).Where("address = ?", address).First(&wallet).Error; err != nil {
		return nil, wrap("get wallet by address", err)
	}
	return &wallet, nil
}

func (r *SQLWalletRepository) CreateWallet(ctx context.Context, wallet *models.Wallet) error {
	return wrap("create wallet", r.db.WithContext(ctx).Create(wallet).Error)
}

func (r *SQLWalletRepository) UpdateWallet(ctx context.Context, wallet *models.Wallet) error {
	return wrap("update wallet", r.db.WithContext(ctx).Save(wallet).Error)
}

func (r *SQLWalletRepository) DeleteWallet(ctx context.Context, wallet *models.Wallet) error {
	return wrap("delete wallet", r.db.WithContext(ctx).Delete(wallet).Error)
}

func (r *SQLWalletRepository) Balance(ctx context.Context, address string, tokenID uuid.UUID) (*decimal.Decimal, error) {
	var balance decimal.Decimal
	result := r.db.WithContext(ctx).Raw("SELECT COALESCE(SUM(amount), 0) as amount FROM transactions WHERE to_address = ? AND token_id = ?", address, tokenID).Scan(&balance)
	if result.Error != nil {
		return nil, wrap("wallet balance", result.Error)
	}
	return &balance, nil
}
