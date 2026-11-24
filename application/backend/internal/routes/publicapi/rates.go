package publicapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"fiatless/internal/ops"
	"fiatless/internal/rates"
	"fiatless/internal/routes"

	"github.com/shopspring/decimal"
)

const (
	errorCodeRatesUnavailable errorCode = "rates_unavailable"
	maximumRateFilterCoins              = 100
)

// Reads stored data only, never a provider; SetSourceState is the operator's POST-only switch.
type RateStore interface {
	List(context.Context, []string, rates.Policy) ([]rates.Rate, error)
	ProviderStatuses(context.Context) ([]rates.ProviderStatus, error)
	SourceStates(context.Context) ([]rates.SourceState, error)
	SetSourceState(ctx context.Context, coinCode, provider string, enabled bool, reason, changedBy string) (rates.SourceState, error)
}

type RatesHandler struct {
	store   RateStore
	policy  rates.Policy
	enabled bool
}

func NewRatesHandler(store RateStore, policy rates.Policy, enabled bool) *RatesHandler {
	return &RatesHandler{store: store, policy: policy, enabled: enabled}
}

func (h *RatesHandler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/rates", adaptError(h.ListRates))
	router.Handle("POST /api/v1/rates/sources", adaptError(h.SetRateSource))
}

func (h *RatesHandler) ListRates(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	if _, err := principalFromRequest(r); err != nil {
		return err
	}
	codes, err := rateCoinCodes(r.URL.RawQuery)
	if err != nil {
		return err
	}
	if h.store == nil {
		return apiError(http.StatusServiceUnavailable, errorCodeRatesUnavailable, "rates are unavailable", nil)
	}
	data, err := h.store.List(r.Context(), codes, h.policy)
	if err != nil {
		if errors.Is(err, rates.ErrUnknownCoin) {
			return unknownCoin("coin_codes", err)
		}
		return apiError(http.StatusServiceUnavailable, errorCodeRatesUnavailable, "rates are unavailable", err)
	}
	providers, err := h.store.ProviderStatuses(r.Context())
	if err != nil {
		return apiError(http.StatusServiceUnavailable, errorCodeRatesUnavailable, "rates are unavailable", err)
	}
	// Unfiltered on purpose: an operator must find a suspension without guessing its coin.
	sources, err := h.store.SourceStates(r.Context())
	if err != nil {
		return apiError(http.StatusServiceUnavailable, errorCodeRatesUnavailable, "rates are unavailable", err)
	}
	if data == nil {
		data = []rates.Rate{}
	}
	response := ratesResponse{Data: data, Providers: make([]providerStatusResponse, 0, len(providers)),
		Sources: make([]sourceStateResponse, 0, len(sources)), CollectionEnabled: h.enabled, QuoteCurrency: "USD"}
	for _, provider := range providers {
		response.Providers = append(response.Providers, providerStatusResponse{
			Provider: provider.Provider, LastAttemptAt: provider.LastAttemptAt, LastSuccessAt: provider.LastSuccessAt,
			NextPollAt: provider.NextPollAt, LastErrorCode: orNull(provider.LastErrorCode),
			ConsecutiveFailures: provider.ConsecutiveFailures,
		})
	}
	for _, source := range sources {
		response.Sources = append(response.Sources, toSourceStateResponse(source))
	}
	return writeJSON(w, http.StatusOK, response)
}

type ratesResponse struct {
	Data              []rates.Rate             `json:"data"`
	Providers         []providerStatusResponse `json:"providers"`
	Sources           []sourceStateResponse    `json:"sources"`
	CollectionEnabled bool                     `json:"collection_enabled"`
	QuoteCurrency     string                   `json:"quote_currency"`
}

type providerStatusResponse struct {
	Provider            string     `json:"provider"`
	LastAttemptAt       *time.Time `json:"last_attempt_at"`
	LastSuccessAt       *time.Time `json:"last_success_at"`
	NextPollAt          *time.Time `json:"next_poll_at"`
	LastErrorCode       *string    `json:"last_error_code"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
}

type sourceStateResponse struct {
	CoinCode      string           `json:"coin_code"`
	Provider      string           `json:"provider"`
	Enabled       bool             `json:"enabled"`
	Reason        *string          `json:"reason"`
	Detail        *string          `json:"detail"`
	ObservedPrice *decimal.Decimal `json:"observed_price"`
	PeerMedian    *decimal.Decimal `json:"peer_median"`
	DeviationBPS  *int             `json:"deviation_bps"`
	ChangedAt     *time.Time       `json:"changed_at"`
	ChangedBy     *string          `json:"changed_by"`
}

func toSourceStateResponse(state rates.SourceState) sourceStateResponse {
	return sourceStateResponse{
		CoinCode: state.CoinCode, Provider: state.Provider, Enabled: state.Enabled, Reason: orNull(state.Reason),
		Detail: orNull(state.Detail), ObservedPrice: state.ObservedPrice, PeerMedian: state.PeerMedian,
		DeviationBPS: state.DeviationBPS, ChangedAt: state.ChangedAt, ChangedBy: orNull(state.ChangedBy),
	}
}

// No value is null, never an empty string.
func orNull(text string) *string {
	if text == "" {
		return nil
	}
	return &text
}

type setRateSourceRequest struct {
	CoinCode string `json:"coin_code"`
	Provider string `json:"provider"`
	Enabled  *bool  `json:"enabled"`
	Reason   string `json:"reason"`
}

// The only way to re-enable a source: the collector only switches off, and a person must look first.
func (h *RatesHandler) SetRateSource(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	var payload setRateSourceRequest
	if err := decodeStrictJSON(w, r, &payload); err != nil {
		return err
	}
	if payload.Enabled == nil {
		return fieldError("enabled", "enabled is required", nil)
	}
	reason := strings.TrimSpace(payload.Reason)
	if !ops.PrintableText(reason) {
		return fieldError("reason", "reason must be 1 to 200 printable characters", nil)
	}
	if !rates.ValidCoinCode(payload.CoinCode) {
		return fieldError("coin_code", "invalid coin code", nil)
	}
	if !rates.SupportedProvider(payload.Provider) {
		return fieldError("provider", "provider is not one of kraken, bitfinex, bitstamp, gemini and coinranking", nil)
	}
	if h.store == nil {
		return apiError(http.StatusServiceUnavailable, errorCodeRatesUnavailable, "rates are unavailable", nil)
	}
	state, err := h.store.SetSourceState(r.Context(), payload.CoinCode, payload.Provider,
		*payload.Enabled, reason, "operator:"+principal.KeyID())
	if err != nil {
		switch {
		case errors.Is(err, rates.ErrUnknownCoin):
			return unknownCoin("coin_code", err)
		case errors.Is(err, rates.ErrUnmappedProvider):
			refused := apiError(http.StatusNotFound, errorCodeNotFound, "provider is not mapped for this coin", err)
			refused.field = "provider"
			return refused
		}
		return apiError(http.StatusServiceUnavailable, errorCodeRatesUnavailable, "rates are unavailable", err)
	}
	return writeJSON(w, http.StatusOK, toSourceStateResponse(state))
}

// One answer on both rates calls: a coin code is the caller's input, not a resource the path names.
func unknownCoin(field string, cause error) error {
	return fieldError(field, "unknown coin code", cause)
}

func rateCoinCodes(rawQuery string) ([]string, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, apiError(http.StatusBadRequest, errorCodeInvalidRequest, "invalid query string", err)
	}
	for key, entries := range values {
		if key != "coin_codes" || len(entries) != 1 || entries[0] == "" {
			return nil, fieldError("coin_codes", "only one non-empty coin_codes parameter is supported", nil)
		}
	}
	if len(values) == 0 {
		return nil, nil
	}
	codes := strings.Split(values.Get("coin_codes"), ",")
	if len(codes) > maximumRateFilterCoins {
		return nil, fieldError("coin_codes", "too many coin codes", nil)
	}
	for index, code := range codes {
		if !rates.ValidCoinCode(code) || slices.Contains(codes[:index], code) {
			return nil, fieldError("coin_codes", "coin codes must be valid and unique", nil)
		}
	}
	return codes, nil
}
