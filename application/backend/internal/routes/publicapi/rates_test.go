package publicapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"fiatless/internal/rates"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

type fakeRateStore struct {
	observations []rates.Observation
	now          time.Time
	catalogue    []string
	codes        []string
	policy       rates.Policy
	calls        int
	listErr      error
	providersErr error
	sources      []rates.SourceState
	sourcesErr   error
	setErr       error
	setCalls     []string
}

func (s *fakeRateStore) List(_ context.Context, codes []string, policy rates.Policy) ([]rates.Rate, error) {
	s.calls++
	s.codes, s.policy = append([]string(nil), codes...), policy
	if s.listErr != nil {
		return nil, s.listErr
	}
	if codes == nil {
		codes = s.catalogue
	}
	result := make([]rates.Rate, 0, len(codes))
	for _, code := range codes {
		result = append(result, rates.Aggregate(uuid.Nil, code, s.observations, s.now, policy))
	}
	return result, nil
}

func (s *fakeRateStore) ProviderStatuses(context.Context) ([]rates.ProviderStatus, error) {
	return nil, s.providersErr
}

func (s *fakeRateStore) SourceStates(context.Context) ([]rates.SourceState, error) {
	return s.sources, s.sourcesErr
}

func (s *fakeRateStore) SetSourceState(_ context.Context, coinCode, provider string, enabled bool, reason, changedBy string) (rates.SourceState, error) {
	s.setCalls = append(s.setCalls, fmt.Sprintf("%s/%s enabled=%t reason=%q by=%s",
		coinCode, provider, enabled, reason, changedBy))
	if s.setErr != nil {
		return rates.SourceState{}, s.setErr
	}
	now := time.Date(2026, 9, 6, 15, 14, 12, 0, time.UTC)
	return rates.SourceState{CoinCode: coinCode, Provider: provider, Enabled: enabled,
		Reason: reason, ChangedAt: &now, ChangedBy: changedBy}, nil
}

func TestRatesReadPersistedDataWhenCollectionIsDisabledAndExpireAtReadTime(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	price := decimal.RequireFromString("9007199254740993.123456789")
	store := &fakeRateStore{now: now, observations: []rates.Observation{
		{CoinCode: "btc", Provider: "bitfinex", Instrument: "tBTCUSD", QuoteCurrency: "USD", Price: price, SourceUpdatedAt: &now, ReceivedAt: now},
		{CoinCode: "btc", Provider: "coinranking", Instrument: "btc", QuoteCurrency: "USD", Price: price, ReceivedAt: now},
		{CoinCode: "btc", Provider: "kraken", Instrument: "XBTUSD", QuoteCurrency: "USD", Price: price, SourceUpdatedAt: &now, ReceivedAt: now},
	}}
	policy := rates.DefaultPolicy()
	handler := NewRatesHandler(store, policy, false)
	request := withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, "/api/v1/rates?coin_codes=btc,trx", nil))
	response := execute(t, handler.ListRates, request)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
	}
	document := decodeJSONDocument(t, response)
	if document["collection_enabled"] != false || document["quote_currency"] != "USD" {
		t.Fatalf("envelope=%v", document)
	}
	if !reflect.DeepEqual(store.codes, []string{"btc", "trx"}) || store.policy != policy {
		t.Fatalf("codes=%v policy=%v", store.codes, store.policy)
	}
	data := document["data"].([]any)
	btc := data[0].(map[string]any)
	if btc["price"] != price.String() || btc["status"] != "fresh" || btc["usable_for_quote"] != true {
		t.Fatalf("exact fresh rate=%v", btc)
	}
	observations := btc["observations"].([]any)
	if observations[1].(map[string]any)["source_updated_at"] != nil {
		t.Fatalf("untimed source acquired a timestamp: %v", observations)
	}
	trx := data[1].(map[string]any)
	if trx["price"] != nil || trx["status"] != "unavailable" || len(trx["observations"].([]any)) != 0 {
		t.Fatalf("unavailable rate=%v", trx)
	}
	if providers, ok := document["providers"].([]any); !ok || len(providers) != 0 {
		t.Fatalf("empty providers must be an array: %v", document["providers"])
	}
	if _, paginated := document["page"]; paginated {
		t.Fatal("bounded rates response unexpectedly has pagination")
	}

	store.now = now.Add(policy.MaxAge)
	response = execute(t, handler.ListRates, request)
	if response.Code != http.StatusOK {
		t.Fatalf("expired read status=%d body=%s", response.Code, response.Body.String())
	}
	btc = decodeJSONDocument(t, response)["data"].([]any)[0].(map[string]any)
	if btc["price"] != nil || btc["status"] != "stale" || btc["usable_for_quote"] != false || len(btc["observations"].([]any)) != 3 {
		t.Fatalf("expired rate must lose its usable price and retain observations: %v", btc)
	}
}

func TestRatesRejectInvalidQueriesBeforeReadingStore(t *testing.T) {
	for _, query := range []string{
		"coin_codes=", "coin_codes", "coin_codes=btc&coin_codes=trx", "coin_codes=btc,btc",
		"coin_codes=btc,", "coin_codes=,btc", "coin_codes=btc,%20trx",
		"coin_codes=%00", "coin_codes=" + strings.Repeat("x", 129),
		"limit=1", "cursor=abc", "quote=USD", "unknown=abc", "coin_codes=%zz", "coin_codes=btc;trx",
	} {
		t.Run(query, func(t *testing.T) {
			store := &fakeRateStore{}
			request := withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, "/api/v1/rates", nil))
			request.URL.RawQuery = query
			response := execute(t, NewRatesHandler(store, rates.DefaultPolicy(), true).ListRates, request)
			assertCodedError(t, response, http.StatusBadRequest, "invalid_request", "public-api-test")
			if store.calls != 0 {
				t.Fatal("invalid query reached the rate store")
			}
		})
	}
}

func TestRatesDefaultToConfiguredCoinsAndClassifyStoreErrors(t *testing.T) {
	request := withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, "/api/v1/rates", nil))
	store := &fakeRateStore{now: time.Now(), catalogue: []string{"btc", "ltc"}}
	response := execute(t, NewRatesHandler(store, rates.DefaultPolicy(), true).ListRates, request)
	if response.Code != http.StatusOK || store.codes != nil {
		t.Fatalf("default selection codes=%v status=%d", store.codes, response.Code)
	}
	data := decodeJSONDocument(t, response)["data"].([]any)
	if len(data) != 2 || data[1].(map[string]any)["coin_code"] != "ltc" {
		t.Fatalf("configured catalogue was not returned: %v", data)
	}
	for name, test := range map[string]struct {
		store  RateStore
		status int
		code   string
	}{
		"nil":                         {nil, http.StatusServiceUnavailable, "rates_unavailable"},
		"quotes unavailable":          {&fakeRateStore{listErr: errors.New("database failure")}, http.StatusServiceUnavailable, "rates_unavailable"},
		"provider status unavailable": {&fakeRateStore{providersErr: errors.New("database failure")}, http.StatusServiceUnavailable, "rates_unavailable"},
		"unknown coin":                {&fakeRateStore{listErr: fmt.Errorf("query: %w", rates.ErrUnknownCoin)}, http.StatusBadRequest, "invalid_request"},
		"source states unavailable":   {&fakeRateStore{sourcesErr: errors.New("database failure")}, http.StatusServiceUnavailable, "rates_unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			response := execute(t, NewRatesHandler(test.store, rates.DefaultPolicy(), false).ListRates, request)
			assertCodedError(t, response, test.status, test.code, "public-api-test")
		})
	}
}

func TestRatesAcceptCustomCoinCodesAndBoundOnlyExplicitFilters(t *testing.T) {
	codes := make([]string, maximumRateFilterCoins+1)
	for index := range codes {
		codes[index] = fmt.Sprintf("coin%d", index)
	}
	for _, selection := range [][]string{{"ltc"}, codes[:maximumRateFilterCoins], codes} {
		store := &fakeRateStore{now: time.Now()}
		request := withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, "/api/v1/rates?coin_codes="+strings.Join(selection, ","), nil))
		response := execute(t, NewRatesHandler(store, rates.DefaultPolicy(), true).ListRates, request)
		if len(selection) > maximumRateFilterCoins {
			assertCodedError(t, response, http.StatusBadRequest, "invalid_request", "public-api-test")
			if store.calls != 0 {
				t.Fatal("oversized filter reached the store")
			}
			continue
		}
		if response.Code != http.StatusOK || !reflect.DeepEqual(store.codes, selection) {
			t.Fatalf("selection=%v codes=%v status=%d body=%s", selection, store.codes, response.Code, response.Body.String())
		}
	}
}

func TestRatesReportEverySourceStateAndItsEvidence(t *testing.T) {
	observed := decimal.RequireFromString("4.95")
	median := decimal.RequireFromString("2.92")
	bps := 6952
	changed := time.Date(2026, 9, 6, 15, 14, 12, 0, time.UTC)
	store := &fakeRateStore{now: time.Now(), catalogue: []string{"btc"}, sources: []rates.SourceState{
		{CoinCode: "btc", Provider: "gemini", Enabled: false, Reason: "outlier",
			Detail:        "price deviated 6952 bps from the 3-source median",
			ObservedPrice: &observed, PeerMedian: &median, DeviationBPS: &bps,
			ChangedAt: &changed, ChangedBy: "collector"},
		{CoinCode: "btc", Provider: "kraken", Enabled: true},
	}}
	request := withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, "/api/v1/rates", nil))
	response := execute(t, NewRatesHandler(store, rates.DefaultPolicy(), true).ListRates, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	sources := decodeJSONDocument(t, response)["sources"].([]any)
	if len(sources) != 2 {
		t.Fatalf("sources=%v", sources)
	}
	suspended := sources[0].(map[string]any)
	if suspended["coin_code"] != "btc" || suspended["provider"] != "gemini" ||
		suspended["enabled"] != false || suspended["reason"] != "outlier" ||
		suspended["detail"] != "price deviated 6952 bps from the 3-source median" ||
		suspended["observed_price"] != "4.95" || suspended["peer_median"] != "2.92" ||
		suspended["changed_by"] != "collector" || suspended["changed_at"] != "2026-09-06T15:14:12Z" {
		t.Fatalf("suspended source entry = %#v", suspended)
	}
	assertJSONNumber(t, suspended["deviation_bps"], "6952")
	healthy := sources[1].(map[string]any)
	if healthy["enabled"] != true || healthy["observed_price"] != nil ||
		healthy["peer_median"] != nil || healthy["deviation_bps"] != nil ||
		healthy["changed_at"] != nil {
		t.Fatalf("never-disabled source carries evidence: %#v", healthy)
	}
}

func postRateSource(t *testing.T, store RateStore, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := withPublicAPIPrincipal(t,
		httptest.NewRequest(http.MethodPost, "/api/v1/rates/sources", strings.NewReader(body)))
	request.Header.Set("Content-Type", "application/json")
	return execute(t, NewRatesHandler(store, rates.DefaultPolicy(), true).SetRateSource, request)
}

func TestSetRateSourceRestoresOnePairAndNamesTheOperator(t *testing.T) {
	store := &fakeRateStore{}
	response := postRateSource(t, store,
		`{"coin_code":"btc","provider":"gemini","enabled":true,"reason":"operator review"}`)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
	}
	document := decodeJSONDocument(t, response)
	if document["coin_code"] != "btc" || document["provider"] != "gemini" ||
		document["enabled"] != true || document["reason"] != "operator review" ||
		document["changed_by"] != "operator:public-api-test-key" ||
		document["observed_price"] != nil || document["peer_median"] != nil ||
		document["deviation_bps"] != nil {
		t.Fatalf("restored entry = %#v", document)
	}
	want := []string{`btc/gemini enabled=true reason="operator review" by=operator:public-api-test-key`}
	if !reflect.DeepEqual(store.setCalls, want) {
		t.Fatalf("store calls = %v, want %v", store.setCalls, want)
	}
}

func TestSetRateSourceRejectsUnknownCoinsUnmappedProvidersAndMalformedBodies(t *testing.T) {
	for name, test := range map[string]struct {
		store   RateStore
		body    string
		status  int
		code    string
		reaches bool
	}{
		"unknown coin": {&fakeRateStore{setErr: fmt.Errorf("lookup: %w", rates.ErrUnknownCoin)},
			`{"coin_code":"nope","provider":"gemini","enabled":false,"reason":"x"}`,
			http.StatusBadRequest, "invalid_request", true},
		"a provider outside the five": {&fakeRateStore{},
			`{"coin_code":"btc","provider":"binance","enabled":false,"reason":"x"}`,
			http.StatusBadRequest, "invalid_request", false},
		"unmapped provider": {&fakeRateStore{setErr: fmt.Errorf("lookup: %w", rates.ErrUnmappedProvider)},
			`{"coin_code":"btc","provider":"bitfinex","enabled":false,"reason":"x"}`,
			http.StatusNotFound, "resource_not_found", true},
		"missing enabled": {&fakeRateStore{},
			`{"coin_code":"btc","provider":"gemini","reason":"x"}`,
			http.StatusBadRequest, "invalid_request", false},
		"missing reason": {&fakeRateStore{},
			`{"coin_code":"btc","provider":"gemini","enabled":true}`,
			http.StatusBadRequest, "invalid_request", false},
		"blank reason": {&fakeRateStore{},
			`{"coin_code":"btc","provider":"gemini","enabled":true,"reason":"   "}`,
			http.StatusBadRequest, "invalid_request", false},
		"control character in reason": {&fakeRateStore{},
			`{"coin_code":"btc","provider":"gemini","enabled":true,"reason":"a\u0007b"}`,
			http.StatusBadRequest, "invalid_request", false},
		"line separator in reason": {&fakeRateStore{},
			`{"coin_code":"btc","provider":"gemini","enabled":true,"reason":"a\u2028b"}`,
			http.StatusBadRequest, "invalid_request", false},
		"only a braille blank as reason": {&fakeRateStore{},
			`{"coin_code":"btc","provider":"gemini","enabled":true,"reason":"\u2800"}`,
			http.StatusBadRequest, "invalid_request", false},
		"invalid coin code": {&fakeRateStore{},
			`{"coin_code":"b tc","provider":"gemini","enabled":true,"reason":"x"}`,
			http.StatusBadRequest, "invalid_request", false},
		"unknown field": {&fakeRateStore{},
			`{"coin_code":"btc","provider":"gemini","enabled":true,"reason":"x","force":true}`,
			http.StatusBadRequest, "invalid_request", false},
		"truncated body": {&fakeRateStore{}, `{"coin_code":`,
			http.StatusBadRequest, "invalid_request", false},
		"trailing value": {&fakeRateStore{},
			`{"coin_code":"btc","provider":"gemini","enabled":true,"reason":"x"} []`,
			http.StatusBadRequest, "invalid_request", false},
		"store unavailable": {nil,
			`{"coin_code":"btc","provider":"gemini","enabled":true,"reason":"x"}`,
			http.StatusServiceUnavailable, "rates_unavailable", false},
		"store failure": {&fakeRateStore{setErr: errors.New("database failure")},
			`{"coin_code":"btc","provider":"gemini","enabled":true,"reason":"x"}`,
			http.StatusServiceUnavailable, "rates_unavailable", true},
	} {
		t.Run(name, func(t *testing.T) {
			response := postRateSource(t, test.store, test.body)
			assertCodedError(t, response, test.status, test.code, "public-api-test")
			if fake, ok := test.store.(*fakeRateStore); ok && (len(fake.setCalls) > 0) != test.reaches {
				t.Fatalf("store calls = %v, reaching the store should be %t", fake.setCalls, test.reaches)
			}
		})
	}
}
