package repositories

import (
	"context"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type BlockchainParseRepository interface {
	GetBlockchainParse(ctx context.Context, blockchainID uuid.UUID) (*models.BlockchainParse, error)
	UpdateBlockchainParse(ctx context.Context, blockchainID uuid.UUID, lastBlockNumber uint64) error
	CreateBlockchainParse(ctx context.Context, blockchainID uuid.UUID, lastBlockNumber *uint64) error
}

type SQLBlockchainParseRepository struct {
	db *gorm.DB
}

func NewSQLBlockchainParseRepository(db *gorm.DB) BlockchainParseRepository {
	return &SQLBlockchainParseRepository{db: db}
}

func (r *SQLBlockchainParseRepository) GetBlockchainParse(ctx context.Context, blockchainID uuid.UUID) (*models.BlockchainParse, error) {
	var blockchainParse models.BlockchainParse
	result := r.db.WithContext(ctx).Model(&models.BlockchainParse{}).Where("blockchain_id = ?", blockchainID).First(&blockchainParse)
	if result.Error != nil {
		return nil, wrap("get blockchain parse", result.Error)
	}
	return &blockchainParse, nil
}

func (r *SQLBlockchainParseRepository) UpdateBlockchainParse(ctx context.Context, blockchainID uuid.UUID, lastBlockNumber uint64) error {
	result := r.db.WithContext(ctx).Model(&models.BlockchainParse{}).Where("blockchain_id = ?", blockchainID).Update("last_block_number", lastBlockNumber)
	if result.Error != nil {
		return wrap("update blockchain parse", result.Error)
	}
	// A zero-row update means the cursor row never existed: the caller believes
	// progress was persisted when it was not, which silently re-scans from the
	// start next cycle. Surface it as a not-found rather than a false success.
	if result.RowsAffected == 0 {
		return wrap("update blockchain parse", gorm.ErrRecordNotFound)
	}
	return nil
}

func (r *SQLBlockchainParseRepository) CreateBlockchainParse(ctx context.Context, blockchainID uuid.UUID, lastBlockNumber *uint64) error {
	blockchainParse := models.BlockchainParse{
		BlockchainID:    blockchainID,
		LastBlockNumber: lastBlockNumber,
	}
	return wrap("create blockchain parse", r.db.WithContext(ctx).Create(&blockchainParse).Error)
}
