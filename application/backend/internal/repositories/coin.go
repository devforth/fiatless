package repositories

import (
	"context"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type CoinRepository interface {
	GetCoin(ctx context.Context, filter *models.Coin) (*models.Coin, error)
	GetCoins(ctx context.Context, filter *models.Coin) ([]models.Coin, error)
	GetCoinWithTokens(ctx context.Context, coinID uuid.UUID) (*models.Coin, error)
	GetTokensByCoin(ctx context.Context, coinID uuid.UUID) ([]models.Token, error)
	// GetTokenDeployment resolves the concrete token deployment of a coin on a
	// given blockchain network — the cross-chain "coin_id + blockchain_id ->
	// token" lookup external integrations need.
	GetTokenDeployment(ctx context.Context, coinID, blockchainID uuid.UUID) (*models.Token, error)
	AddCoin(ctx context.Context, coin *models.Coin) error
}

type SQLCoinRepository struct {
	db *gorm.DB
}

func NewSQLCoinRepository(db *gorm.DB) CoinRepository {
	return &SQLCoinRepository{db: db}
}

func (r *SQLCoinRepository) GetCoin(ctx context.Context, filter *models.Coin) (*models.Coin, error) {
	var coin models.Coin
	result := r.db.WithContext(ctx).Where(filter).First(&coin)
	if result.Error != nil {
		return nil, wrap("get coin", result.Error)
	}
	return &coin, nil
}

func (r *SQLCoinRepository) GetCoins(ctx context.Context, filter *models.Coin) ([]models.Coin, error) {
	var coins []models.Coin
	query := r.db.WithContext(ctx).Model(&models.Coin{})
	if filter != nil {
		query = query.Where(filter)
	}
	if err := query.Find(&coins).Error; err != nil {
		return nil, wrap("list coins", err)
	}
	return coins, nil
}

func (r *SQLCoinRepository) GetCoinWithTokens(ctx context.Context, coinID uuid.UUID) (*models.Coin, error) {
	var coin models.Coin
	result := r.db.WithContext(ctx).Preload("Tokens").Where(&models.Coin{ID: coinID}).First(&coin)
	if result.Error != nil {
		return nil, wrap("get coin with tokens", result.Error)
	}
	return &coin, nil
}

func (r *SQLCoinRepository) GetTokensByCoin(ctx context.Context, coinID uuid.UUID) ([]models.Token, error) {
	var tokens []models.Token
	if err := r.db.WithContext(ctx).Where(&models.Token{CoinID: coinID}).Find(&tokens).Error; err != nil {
		return nil, wrap("list tokens by coin", err)
	}
	return tokens, nil
}

func (r *SQLCoinRepository) GetTokenDeployment(ctx context.Context, coinID, blockchainID uuid.UUID) (*models.Token, error) {
	var token models.Token
	result := r.db.WithContext(ctx).
		Where(&models.Token{CoinID: coinID, BlockchainID: blockchainID}).
		First(&token)
	if result.Error != nil {
		return nil, wrap("get token deployment", result.Error)
	}
	return &token, nil
}

func (r *SQLCoinRepository) AddCoin(ctx context.Context, coin *models.Coin) error {
	return wrap("add coin", r.db.WithContext(ctx).Create(coin).Error)
}
