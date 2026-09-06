package publicapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"fiatless/internal/rates"
	"fiatless/internal/routes"
)

const (
	errorCodeRatesUnavailable errorCode = "rates_unavailable"
	maximumRateFilterCoins              = 100
)

// RateStore reads shared reference data; it never fetches from a provider on a
// customer request. Collection and serving have independent lifecycles.
type RateStore interface {
	List(context.Context, []string, rates.Policy) ([]rates.Rate, error)
	ProviderStatuses(context.Context) ([]rates.ProviderStatus, error)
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
	if data == nil {
		data = []rates.Rate{}
	}
	if providers == nil {
		providers = []rates.ProviderStatus{}
	}
	return writeJSON(w, http.StatusOK, struct {
		Data              []rates.Rate           `json:"data"`
		Providers         []rates.ProviderStatus `json:"providers"`
		CollectionEnabled bool                   `json:"collection_enabled"`
		QuoteCurrency     string                 `json:"quote_currency"`
	}{data, providers, h.enabled, "USD"})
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
