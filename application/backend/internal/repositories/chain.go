package repositories

import (
	"context"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type ChainRepository interface {
	GetChain(ctx context.Context, filter *models.Chain) (*models.Chain, error)
	GetChains(ctx context.Context, filter *models.Chain) ([]models.Chain, error)
	GetChainWithNetworks(ctx context.Context, chainID uuid.UUID) (*models.Chain, error)
	// GetNetwork resolves the concrete blockchain network row for a chain by
	// (chain_id, network).
	GetNetwork(ctx context.Context, chainID uuid.UUID, network models.BlockchainNetwork) (*models.Blockchain, error)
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

func (r *SQLChainRepository) GetChains(ctx context.Context, filter *models.Chain) ([]models.Chain, error) {
	var chains []models.Chain
	query := r.db.WithContext(ctx).Model(&models.Chain{})
	if filter != nil {
		query = query.Where(filter)
	}
	if err := query.Find(&chains).Error; err != nil {
		return nil, wrap("list chains", err)
	}
	return chains, nil
}

func (r *SQLChainRepository) GetChainWithNetworks(ctx context.Context, chainID uuid.UUID) (*models.Chain, error) {
	var chain models.Chain
	result := r.db.WithContext(ctx).Preload("Networks").Where(&models.Chain{ID: chainID}).First(&chain)
	if result.Error != nil {
		return nil, wrap("get chain with networks", result.Error)
	}
	return &chain, nil
}

func (r *SQLChainRepository) GetNetwork(ctx context.Context, chainID uuid.UUID, network models.BlockchainNetwork) (*models.Blockchain, error) {
	var blockchain models.Blockchain
	result := r.db.WithContext(ctx).
		Where(&models.Blockchain{ChainID: chainID, Network: network}).
		First(&blockchain)
	if result.Error != nil {
		return nil, wrap("get chain network", result.Error)
	}
	return &blockchain, nil
}

func (r *SQLChainRepository) AddChain(ctx context.Context, chain *models.Chain) error {
	return wrap("add chain", r.db.WithContext(ctx).Create(chain).Error)
}
