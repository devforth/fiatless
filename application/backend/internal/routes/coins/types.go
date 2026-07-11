package coins

import "github.com/google/uuid"

type GetCoinsRequest struct {
	IncludeInactive bool `in:"query=includeInactive"`
}

type GetCoinRequest struct {
	CoinID string `in:"path=coin_id"`
}

type GetCoinTokensRequest struct {
	CoinID          string `in:"path=coin_id"`
	IncludeInactive bool   `in:"query=includeInactive"`
}

type ResolveTokenRequest struct {
	CoinID       string `in:"path=coin_id"`
	BlockchainID string `in:"query=blockchainId"`
}

type GetCoinResponse struct {
	ID          uuid.UUID `json:"id"`
	Code        string    `json:"code"`
	Name        string    `json:"name"`
	Symbol      string    `json:"symbol"`
	LogoURL     string    `json:"logoUrl"`
	YahooSymbol string    `json:"yahooSymbol,omitempty"`
	IsActive    bool      `json:"isActive"`
}

type GetCoinsResponse struct {
	Coins []GetCoinResponse `json:"coins"`
}
