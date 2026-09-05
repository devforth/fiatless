package coins

import "github.com/google/uuid"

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
