package coins

import "github.com/google/uuid"

type CoinResponse struct {
	ID      uuid.UUID `json:"id"`
	Code    string    `json:"code"`
	Name    string    `json:"name"`
	Symbol  string    `json:"symbol"`
	LogoURL *string   `json:"logo_url"`
}

type CoinsResponse struct {
	Data []CoinResponse `json:"data"`
}

type CreateCoinRequestBody struct {
	Code        string            `json:"code"`
	Name        string            `json:"name"`
	Symbol      string            `json:"symbol"`
	LogoURL     string            `json:"logo_url"`
	RateSources map[string]string `json:"rate_sources"`
}
