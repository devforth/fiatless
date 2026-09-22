package coins

import (
	"time"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

type GetCoinResponse struct {
	ID       uuid.UUID `json:"id"`
	Code     string    `json:"code"`
	Name     string    `json:"name"`
	Symbol   string    `json:"symbol"`
	LogoURL  string    `json:"logoUrl"`
	IsActive bool      `json:"isActive"`
}

type GetCoinsResponse struct {
	Coins []GetCoinResponse `json:"coins"`
}

type GetTokenResponse struct {
	ID              uuid.UUID        `json:"id"`
	CoinID          uuid.UUID        `json:"coinId"`
	ContractAddress *string          `json:"contractAddress,omitempty"`
	Type            models.TokenType `json:"type"`
	Name            string           `json:"name"`
	Symbol          string           `json:"symbol"`
	BlockchainID    uuid.UUID        `json:"blockchainId"`
	LogoURL         string           `json:"logoUrl"`
	CreatedAt       time.Time        `json:"createdAt"`
}

type GetTokensResponse struct {
	Tokens []GetTokenResponse `json:"tokens"`
}

type CreateCoinRequestBody struct {
	Code        string            `json:"code"`
	Name        string            `json:"name"`
	Symbol      string            `json:"symbol"`
	LogoURL     string            `json:"logo_url"`
	IsActive    bool              `json:"is_active"`
	RateSources map[string]string `json:"rate_sources"`
}
