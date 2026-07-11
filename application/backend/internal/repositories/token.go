package repositories

import (
	"context"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type TokenRepository interface {
	GetTokensByType(ctx context.Context, tokenType models.TokenType) ([]models.Token, error)
	GetTokensByTypeAndBlockchain(ctx context.Context, tokenType models.TokenType, blockchainID uuid.UUID) ([]models.Token, error)
	GetToken(ctx context.Context, token *models.Token) (*models.Token, error)
	GetTokens(ctx context.Context, token *models.Token) ([]models.Token, error)
	GetActiveTokens(ctx context.Context, token *models.Token) ([]models.Token, error)
	GetTokensByBlockchains(ctx context.Context, token *models.Token, blockchainIDs []uuid.UUID) ([]models.Token, error)
	GetActiveTokensByBlockchains(ctx context.Context, token *models.Token, blockchainIDs []uuid.UUID) ([]models.Token, error)
	GetTokenByBlockchainAndContractAddress(ctx context.Context, blockchainID uuid.UUID, contractAddress *string) (*models.Token, error)
	AddToken(ctx context.Context, token *models.Token) error
}

type SQLTokenRepository struct {
	db *gorm.DB
}

func NewSQLTokenRepository(db *gorm.DB) TokenRepository {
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

func (r *SQLTokenRepository) GetTokensByBlockchains(ctx context.Context, token *models.Token, blockchainIDs []uuid.UUID) ([]models.Token, error) {
	var tokens []models.Token

	query := r.tokensQuery(ctx, token).Where("tokens.blockchain_id IN ?", blockchainIDs)

	result := query.Find(&tokens)
	if result.Error != nil {
		return nil, wrap("list tokens by blockchains", result.Error)
	}

	return tokens, nil
}

func (r *SQLTokenRepository) GetActiveTokensByBlockchains(ctx context.Context, token *models.Token, blockchainIDs []uuid.UUID) ([]models.Token, error) {
	var tokens []models.Token

	query := r.activeTokensQuery(ctx, token).Where("tokens.blockchain_id IN ?", blockchainIDs)

	result := query.Find(&tokens)
	if result.Error != nil {
		return nil, wrap("list active tokens by blockchains", result.Error)
	}

	return tokens, nil
}

func (r *SQLTokenRepository) GetTokensByType(ctx context.Context, tokenType models.TokenType) ([]models.Token, error) {
	return r.GetTokens(ctx, &models.Token{Type: tokenType})
}

func (r *SQLTokenRepository) GetTokensByTypeAndBlockchain(ctx context.Context, tokenType models.TokenType, blockchainID uuid.UUID) ([]models.Token, error) {
	return r.GetTokens(ctx, &models.Token{Type: tokenType, BlockchainID: blockchainID})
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
