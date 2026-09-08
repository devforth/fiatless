package repositories

import (
	"context"
	"fiatless/internal/models"

	"gorm.io/gorm"
)

type ChainRepository interface {
	GetChain(ctx context.Context, filter *models.Chain) (*models.Chain, error)
	AddChain(ctx context.Context, chain *models.Chain) error
}

type SQLChainRepository struct {
	db *gorm.DB
}

func NewSQLChainRepository(db *gorm.DB) ChainRepository {
	return &SQLChainRepository{db: db}
}

func (r *SQLChainRepository) GetChain(ctx context.Context, filter *models.Chain) (*models.Chain, error) {
	var chain models.Chain
	result := r.db.WithContext(ctx).Where(filter).First(&chain)
	if result.Error != nil {
		return nil, wrap("get chain", result.Error)
	}
	return &chain, nil
}

func (r *SQLChainRepository) AddChain(ctx context.Context, chain *models.Chain) error {
	return wrap("add chain", r.db.WithContext(ctx).Create(chain).Error)
}
