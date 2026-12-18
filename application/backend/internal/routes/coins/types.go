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

// The coin's whole price-source mapping: a provider left out or empty has no source. The console's audit row records
// it and names the person.
type SetRateSourcesRequestBody struct {
	RateSources         map[string]string `json:"rate_sources"`
	Reason              string            `json:"reason"`
	ConsoleAuditEventID uuid.UUID         `json:"console_audit_event_id"`
}

type CreateCoinRequestBody struct {
	Code                string            `json:"code"`
	Name                string            `json:"name"`
	Symbol              string            `json:"symbol"`
	LogoURL             string            `json:"logo_url"`
	RateSources         map[string]string `json:"rate_sources"`
	ConsoleAuditEventID uuid.UUID         `json:"console_audit_event_id"`
}
