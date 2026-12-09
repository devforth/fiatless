package repositories

import (
	"context"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"gorm.io/gorm"
)

type SQLCoinRepository struct {
	db *gorm.DB
}

func NewSQLCoinRepository(db *gorm.DB) *SQLCoinRepository {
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

func (r *SQLCoinRepository) AddCoin(ctx context.Context, coin *models.Coin) error {
	return wrap("add coin", r.db.WithContext(ctx).Create(coin).Error)
}
