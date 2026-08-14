package repositories

import (
	"context"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

type WalletRepository interface {
	GetWalletByAddress(ctx context.Context, address string) (*models.Wallet, error)
	GetWalletByMetadataIDAndAddress(ctx context.Context, metadataID uuid.UUID, address string) (*models.Wallet, error)
	GetWalletByID(ctx context.Context, id uuid.UUID) (*models.Wallet, error)
	GetWalletsByMetadataID(ctx context.Context, metadataID uuid.UUID) ([]*models.Wallet, error)
	CreateWallet(ctx context.Context, wallet *models.Wallet) error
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

// Balance sums the LEGACY `transactions` ledger and has no production caller.
// Nothing writes that table any more, so it returns 0 for every address and
// token — see SQLTransactionRepository.GetBalance for the full account. It used
// to back GET /api/v1/tron/{address}/balance?include_trc20=true, which was
// removed for exactly that reason. Project balances come from
// project_asset_postings.
func (r *SQLWalletRepository) Balance(ctx context.Context, address string, tokenID uuid.UUID) (*decimal.Decimal, error) {
	var balance decimal.Decimal
	result := r.db.WithContext(ctx).Raw("SELECT COALESCE(SUM(amount), 0) as amount FROM transactions WHERE to_address = ? AND token_id = ?", address, tokenID).Scan(&balance)
	if result.Error != nil {
		return nil, wrap("wallet balance", result.Error)
	}
	return &balance, nil
}
