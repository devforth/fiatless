package publicapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"fiatless/internal/rates"
	"fiatless/internal/routes"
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
			return apiError(http.StatusBadRequest, errorCodeInvalidRequest, "unknown coin code", err)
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
	if providers == nil {
		providers = []rates.ProviderStatus{}
	}
	if sources == nil {
		sources = []rates.SourceState{}
	}
	return writeJSON(w, http.StatusOK, ratesResponse{data, providers, sources, h.enabled, "USD"})
}

type ratesResponse struct {
	Data              []rates.Rate           `json:"data"`
	Providers         []rates.ProviderStatus `json:"providers"`
	Sources           []rates.SourceState    `json:"sources"`
	CollectionEnabled bool                   `json:"collection_enabled"`
	QuoteCurrency     string                 `json:"quote_currency"`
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
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, "enabled is required", nil)
	}
	reason := strings.TrimSpace(payload.Reason)
	if reason == "" || len(reason) > 200 || strings.IndexFunc(reason, unicode.IsControl) != -1 {
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest,
			"reason must be 1 to 200 printable characters", nil)
	}
	if !rates.ValidCoinCode(payload.CoinCode) {
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, "invalid coin code", nil)
	}
	if h.store == nil {
		return apiError(http.StatusServiceUnavailable, errorCodeRatesUnavailable, "rates are unavailable", nil)
	}
	state, err := h.store.SetSourceState(r.Context(), payload.CoinCode, payload.Provider,
		*payload.Enabled, reason, "operator:"+principal.KeyID())
	if err != nil {
		switch {
		case errors.Is(err, rates.ErrUnknownCoin):
			return apiError(http.StatusNotFound, errorCodeNotFound, "unknown coin code", err)
		case errors.Is(err, rates.ErrUnmappedProvider):
			return apiError(http.StatusNotFound, errorCodeNotFound, "provider is not mapped for this coin", err)
		}
		return apiError(http.StatusServiceUnavailable, errorCodeRatesUnavailable, "rates are unavailable", err)
	}
	return writeJSON(w, http.StatusOK, state)
}

func rateCoinCodes(rawQuery string) ([]string, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, apiError(http.StatusBadRequest, errorCodeInvalidRequest, "invalid query string", err)
	}
	for key, entries := range values {
		if key != "coin_codes" || len(entries) != 1 || entries[0] == "" {
			return nil, apiError(http.StatusBadRequest, errorCodeInvalidRequest, "only one non-empty coin_codes parameter is supported", nil)
		}
	}
	if len(values) == 0 {
		return nil, nil
	}
	codes := strings.Split(values.Get("coin_codes"), ",")
	if len(codes) > maximumRateFilterCoins {
		return nil, apiError(http.StatusBadRequest, errorCodeInvalidRequest, "too many coin codes", nil)
	}
	for index, code := range codes {
		if !rates.ValidCoinCode(code) || slices.Contains(codes[:index], code) {
			return nil, apiError(http.StatusBadRequest, errorCodeInvalidRequest, "coin codes must be valid and unique", nil)
		}
	}
	return codes, nil
}
