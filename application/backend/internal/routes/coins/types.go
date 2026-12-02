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

// The coin's whole price-source mapping: a provider left out or empty has no source.
type SetRateSourcesRequestBody struct {
	RateSources map[string]string `json:"rate_sources"`
	Reason      string            `json:"reason"`
}

type CreateCoinRequestBody struct {
	Code        string            `json:"code"`
	Name        string            `json:"name"`
	Symbol      string            `json:"symbol"`
	LogoURL     string            `json:"logo_url"`
	RateSources map[string]string `json:"rate_sources"`
}
