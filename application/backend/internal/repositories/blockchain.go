package repositories

import (
	"context"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type BlockchainRepository interface {
	GetBlockchain(ctx context.Context, blockchain *models.Blockchain) (*models.Blockchain, error)
	GetBlockchainByID(ctx context.Context, id uuid.UUID) (*models.Blockchain, error)
	GetBlockchainBySymbol(ctx context.Context, symbol string) (*models.Blockchain, error)
	GetBlockchainBySymbolAndNetwork(ctx context.Context, symbol string, network models.BlockchainNetwork) (*models.Blockchain, error)
	GetBlockchains(ctx context.Context, filter *models.Blockchain) ([]*models.Blockchain, error)
	GetActiveBlockchains(ctx context.Context, filter *models.Blockchain) ([]*models.Blockchain, error)
	AddBlockchain(ctx context.Context, blockchain *models.Blockchain) error
}

type SQLBlockchainRepository struct {
	db *gorm.DB
}

func NewSQLBlockchainRepository(db *gorm.DB) BlockchainRepository {
	return &SQLBlockchainRepository{
		db: db,
	}
}

func (r *SQLBlockchainRepository) GetBlockchain(ctx context.Context, blockchain *models.Blockchain) (*models.Blockchain, error) {
	var blockchainResult models.Blockchain

	result := r.blockchainsQuery(ctx, blockchain).First(&blockchainResult)
	if result.Error != nil {
		return nil, wrap("get blockchain", result.Error)
	}

	return &blockchainResult, nil
}

func (r *SQLBlockchainRepository) GetBlockchainByID(ctx context.Context, id uuid.UUID) (*models.Blockchain, error) {
	return r.GetBlockchain(ctx, &models.Blockchain{ID: id})
}

func (r *SQLBlockchainRepository) GetBlockchainBySymbol(ctx context.Context, symbol string) (*models.Blockchain, error) {
	return r.GetBlockchain(ctx, &models.Blockchain{Symbol: symbol})
}

func (r *SQLBlockchainRepository) GetBlockchainBySymbolAndNetwork(ctx context.Context, symbol string, network models.BlockchainNetwork) (*models.Blockchain, error) {
	return r.GetBlockchain(ctx, &models.Blockchain{Symbol: symbol, Network: network})
}

func (r *SQLBlockchainRepository) AddBlockchain(ctx context.Context, blockchain *models.Blockchain) error {
	return wrap("add blockchain", r.db.WithContext(ctx).Create(blockchain).Error)
}

func (r *SQLBlockchainRepository) GetBlockchains(ctx context.Context, filter *models.Blockchain) ([]*models.Blockchain, error) {
	var blockchains []*models.Blockchain
	query := r.blockchainsQuery(ctx, filter)
	if err := query.Find(&blockchains).Error; err != nil {
		return nil, wrap("list blockchains", err)
	}
	return blockchains, nil
}

func (r *SQLBlockchainRepository) GetActiveBlockchains(ctx context.Context, filter *models.Blockchain) ([]*models.Blockchain, error) {
	var blockchains []*models.Blockchain
	query := r.blockchainsQuery(ctx, filter).
		Joins("JOIN chains ON chains.id = blockchains.chain_id").
		Where("chains.is_active = ?", true)
	if err := query.Find(&blockchains).Error; err != nil {
		return nil, wrap("list active blockchains", err)
	}
	return blockchains, nil
}

func (r *SQLBlockchainRepository) blockchainsQuery(ctx context.Context, filter *models.Blockchain) *gorm.DB {
	query := r.db.WithContext(ctx).Model(&models.Blockchain{}).Preload("Chain")
	if filter != nil {
		query = query.Where(filter)
	}
	return query
}
