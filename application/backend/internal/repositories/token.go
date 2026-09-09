package repositories

import (
	"context"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type SQLTokenRepository struct {
	db *gorm.DB
}

func NewSQLTokenRepository(db *gorm.DB) *SQLTokenRepository {
	return &SQLTokenRepository{
		db: db,
	}
}

func (r *SQLTokenRepository) tokensQuery(ctx context.Context, token *models.Token) *gorm.DB {
	query := r.db.WithContext(ctx).Model(&models.Token{}).Preload("Coin")
	if token != nil {
		query = query.Where(token)
	}
	return query
}

func (r *SQLTokenRepository) activeTokensQuery(ctx context.Context, token *models.Token) *gorm.DB {
	return r.tokensQuery(ctx, token).
		Joins("JOIN coins ON coins.id = tokens.coin_id").
		Where("coins.is_active = ?", true)
}

func (r *SQLTokenRepository) GetToken(ctx context.Context, token *models.Token) (*models.Token, error) {
	var tokenResult models.Token

	result := r.tokensQuery(ctx, token).First(&tokenResult)
	if result.Error != nil {
		return nil, wrap("get token", result.Error)
	}

	return &tokenResult, nil
}

func (r *SQLTokenRepository) GetTokens(ctx context.Context, token *models.Token) ([]models.Token, error) {
	var tokens []models.Token

	result := r.tokensQuery(ctx, token).Find(&tokens)
	if result.Error != nil {
		return nil, wrap("list tokens", result.Error)
	}

	return tokens, nil
}

func (r *SQLTokenRepository) GetActiveTokens(ctx context.Context, token *models.Token) ([]models.Token, error) {
	var tokens []models.Token

	result := r.activeTokensQuery(ctx, token).Find(&tokens)
	if result.Error != nil {
		return nil, wrap("list active tokens", result.Error)
	}

	return tokens, nil
}

// GetTokenByBlockchainAndContractAddress resolves a token deployment by its
// (blockchain, contract) pair. Scoping by blockchain is required because the
// same contract string can appear on multiple chains (e.g. deterministic EVM
// deployments), so a contract-only lookup is ambiguous.
func (r *SQLTokenRepository) GetTokenByBlockchainAndContractAddress(ctx context.Context, blockchainID uuid.UUID, contractAddress *string) (*models.Token, error) {
	return r.GetToken(ctx, &models.Token{BlockchainID: blockchainID, ContractAddress: contractAddress})
}

func (r *SQLTokenRepository) AddToken(ctx context.Context, token *models.Token) error {
	return wrap("add token", r.db.WithContext(ctx).Create(token).Error)
}
