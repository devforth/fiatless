package routes

import (
	"fiatless/internal/models"
	"time"

	"github.com/google/uuid"
)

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

type GetMainWalletAddressResponse struct {
	Address string `json:"address"`
}

type ValidateAddressRequestBody struct {
	Address string `json:"address"`
}

type ValidateAddressResponse struct {
	Valid bool   `json:"valid"`
	Error string `json:"error,omitempty"`
}
