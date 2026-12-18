package publicapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/rates"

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

func (s *fakeRateStore) Quoted(_ context.Context, codes []string, policy rates.Policy) ([]rates.Rate, error) {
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
		result = append(result, rates.Aggregate(code, s.observations, s.now, policy))
	}
	return result, nil
}

func (s *fakeRateStore) ProviderStatuses(context.Context) ([]rates.ProviderStatus, error) {
	return nil, s.providersErr
}

func (s *fakeRateStore) SourceStates(context.Context) ([]rates.SourceState, error) {
	return s.sources, s.sourcesErr
}

func (s *fakeRateStore) SetSourceState(_ context.Context, coinCode, provider string, enabled bool, reason,
	changedBy string, _ rates.SourceStateBinding) (rates.SourceState, error) {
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
		{CoinCode: "btc", Provider: "bitfinex", Instrument: "tBTCUSD", Price: price, SourceUpdatedAt: &now, ReceivedAt: now},
		{CoinCode: "btc", Provider: "btse", Instrument: "BTC-USD", Price: price, ReceivedAt: now},
		{CoinCode: "btc", Provider: "kraken", Instrument: "XBTUSD", Price: price, SourceUpdatedAt: &now, ReceivedAt: now},
	}}
	policy := rates.DefaultPolicy()
	handler := NewRatesHandler(store, policy, false)
	request := withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, "/api/v1/rates?codes=btc,trx", nil))
	response := execute(t, handler.ListRates, request)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
	}
	assertMatchesSpec(t, "listRates", response.Code, response.Body.Bytes())
	document := decodeJSONDocument(t, response)
	// A merchant's read is the rates alone: providers, sources and observations are the operator's.
	if len(document) != 1 {
		t.Fatalf("envelope=%v, want data alone", document)
	}
	if !reflect.DeepEqual(store.codes, []string{"btc", "trx"}) || store.policy != policy {
		t.Fatalf("codes=%v policy=%v", store.codes, store.policy)
	}
	data := document["data"].([]any)
	btc := data[0].(map[string]any)
	if btc["code"] != "btc" || btc["price_usd"] != price.String() || btc["status"] != "fresh" {
		t.Fatalf("exact fresh rate=%v", btc)
	}
	if fields := slices.Sorted(maps.Keys(btc)); !slices.Equal(fields, []string{"as_of", "code", "expires_at", "price_usd",
		"status"}) {
		t.Fatalf("a rate carries %v, want code, price_usd, status, as_of and expires_at", fields)
	}
	trx := data[1].(map[string]any)
	if trx["price_usd"] != nil || trx["status"] != "unavailable" {
		t.Fatalf("unavailable rate=%v", trx)
	}

	sources := func() map[string]any {
		t.Helper()
		response := execute(t, handler.ListRateSources, withPublicAPIPrincipal(t,
			httptest.NewRequest(http.MethodGet, "/api/v1/admin/rates/sources", nil)))
		if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
		}
		assertMatchesSpec(t, "listRateSources", response.Code, response.Body.Bytes())
		return decodeJSONDocument(t, response)
	}
	store.catalogue = []string{"btc", "trx"}
	read := sources()
	if read["collection_enabled"] != false || len(read["providers"].([]any)) != 0 {
		t.Fatalf("sources = %v, want collection off and an empty providers array", read)
	}
	if store.codes != nil {
		t.Fatalf("the operator read asked for %v, want every coin", store.codes)
	}
	observations := read["observations"].([]any)
	contributing := map[string]any{}
	for _, raw := range observations {
		observation := raw.(map[string]any)
		contributing[observation["provider"].(string)] = observation["contributes"]
		if observation["provider"] == "btse" && observation["source_updated_at"] != nil {
			t.Fatalf("untimed source acquired a timestamp: %v", observation)
		}
	}
	// The untimed source backs no fresh price; the two timed ones do.
	if want := map[string]any{"bitfinex": true, "btse": false, "kraken": true}; !reflect.DeepEqual(contributing, want) {
		t.Fatalf("observations contribute %v, want %v", contributing, want)
	}

	store.now = now.Add(policy.MaxAge)
	response = execute(t, handler.ListRates, request)
	if response.Code != http.StatusOK {
		t.Fatalf("expired read status=%d body=%s", response.Code, response.Body.String())
	}
	btc = decodeJSONDocument(t, response)["data"].([]any)[0].(map[string]any)
	if btc["price_usd"] != nil || btc["status"] != "stale" {
		t.Fatalf("expired rate must lose its usable price: %v", btc)
	}
	observations = sources()["observations"].([]any)
	if len(observations) != 3 {
		t.Fatalf("an expired rate keeps its evidence: %v", observations)
	}
	for _, raw := range observations {
		if raw.(map[string]any)["contributes"] != false {
			t.Fatalf("an expired observation still backs the price: %v", raw)
		}
	}
}

func TestRatesRejectInvalidQueriesBeforeReadingStore(t *testing.T) {
	for _, query := range []string{
		"codes=", "codes", "codes=btc&codes=trx", "codes=btc,btc", "codes=btc,BTC",
		"codes=btc,", "codes=,btc", "codes=btc,%20trx",
		"codes=%00", "codes=" + strings.Repeat("x", 129), "coin_codes=btc",
		"limit=1", "cursor=abc", "quote=USD", "unknown=abc", "codes=%zz", "codes=btc;trx",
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
	if len(data) != 2 || data[1].(map[string]any)["code"] != "ltc" {
		t.Fatalf("configured catalogue was not returned: %v", data)
	}
	for name, test := range map[string]struct {
		store  RateStore
		status int
		code   string
	}{
		"nil":                {nil, http.StatusServiceUnavailable, "rates_unavailable"},
		"quotes unavailable": {&fakeRateStore{listErr: errors.New("database failure")}, http.StatusServiceUnavailable, "rates_unavailable"},
		"unknown coin":       {&fakeRateStore{listErr: fmt.Errorf("query: %w", rates.ErrUnknownCoin)}, http.StatusBadRequest, "invalid_request"},
	} {
		t.Run(name, func(t *testing.T) {
			response := execute(t, NewRatesHandler(test.store, rates.DefaultPolicy(), false).ListRates, request)
			assertCodedError(t, response, test.status, test.code, "public-api-test")
		})
	}
	// A merchant's read never waits on what only the operator's shows.
	broken := &fakeRateStore{now: time.Now(), providersErr: errors.New("down"), sourcesErr: errors.New("down")}
	if response := execute(t, NewRatesHandler(broken, rates.DefaultPolicy(), true).ListRates, request); response.Code !=
		http.StatusOK {
		t.Fatalf("rates with provider and source reads down = %d %s, want 200", response.Code, response.Body.String())
	}
	sources := withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, "/api/v1/admin/rates/sources", nil))
	for name, store := range map[string]RateStore{
		"nil":                         nil,
		"quotes unavailable":          &fakeRateStore{listErr: errors.New("database failure")},
		"provider status unavailable": &fakeRateStore{providersErr: errors.New("database failure")},
		"source states unavailable":   &fakeRateStore{sourcesErr: errors.New("database failure")},
	} {
		t.Run("sources: "+name, func(t *testing.T) {
			response := execute(t, NewRatesHandler(store, rates.DefaultPolicy(), false).ListRateSources, sources)
			assertCodedError(t, response, http.StatusServiceUnavailable, "rates_unavailable", "public-api-test")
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
		request := withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, "/api/v1/rates?codes="+strings.Join(selection, ","), nil))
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
	bps, peers := 6952, 3
	changed := time.Date(2026, 9, 6, 15, 14, 12, 0, time.UTC)
	store := &fakeRateStore{now: time.Now(), catalogue: []string{"btc"}, sources: []rates.SourceState{
		{CoinCode: "btc", Provider: "gemini", Enabled: false, Reason: "outlier",
			ObservedPrice: &observed, PeerMedian: &median, PeerCount: &peers, DeviationBPS: &bps,
			ChangedAt: &changed, ChangedBy: "collector"},
		{CoinCode: "btc", Provider: "kraken", Enabled: true},
	}}
	request := withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, "/api/v1/admin/rates/sources", nil))
	response := execute(t, NewRatesHandler(store, rates.DefaultPolicy(), true).ListRateSources, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	sources := decodeJSONDocument(t, response)["sources"].([]any)
	if len(sources) != 2 {
		t.Fatalf("sources=%v", sources)
	}
	suspended := sources[0].(map[string]any)
	if suspended["code"] != "btc" || suspended["provider"] != "gemini" ||
		suspended["enabled"] != false || suspended["reason"] != "outlier" ||
		suspended["observed_price"] != "4.95" || suspended["peer_median"] != "2.92" ||
		suspended["by"] != "collector" || suspended["at"] != "2026-09-06T15:14:12Z" {
		t.Fatalf("suspended source entry = %#v", suspended)
	}
	assertJSONNumber(t, suspended["deviation_bps"], "6952")
	assertJSONNumber(t, suspended["peer_count"], "3")
	healthy := sources[1].(map[string]any)
	if healthy["enabled"] != true || healthy["observed_price"] != nil ||
		healthy["peer_median"] != nil || healthy["deviation_bps"] != nil ||
		healthy["at"] != nil {
		t.Fatalf("never-disabled source carries evidence: %#v", healthy)
	}
}

// The console's row is checked by the store, on its transaction; a body naming none gets one, as the console sends.
func postRateSource(t *testing.T, store RateStore, body string) *httptest.ResponseRecorder {
	t.Helper()
	if !strings.Contains(body, "console_audit_event_id") {
		body = strings.Replace(body, `{"code":`, `{"console_audit_event_id":"`+uuid.NewString()+`","code":`, 1)
	}
	request := withPublicAPIPrincipal(t,
		httptest.NewRequest(http.MethodPost, "/api/v1/admin/rates/sources", strings.NewReader(body)))
	request.Header.Set("Content-Type", "application/json")
	return execute(t, NewRatesHandler(store, rates.DefaultPolicy(), true).SetRateSource, request)
}

func TestSetRateSourceRestoresOnePairAndNamesTheOperator(t *testing.T) {
	store := &fakeRateStore{}
	response := postRateSource(t, store,
		`{"code":"btc","provider":"gemini","enabled":true,"reason":"operator review"}`)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
	}
	document := decodeJSONDocument(t, response)
	if document["code"] != "btc" || document["provider"] != "gemini" ||
		document["enabled"] != true || document["reason"] != "operator review" ||
		document["by"] != "operator:public-api-test-key" ||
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
			`{"code":"nope","provider":"gemini","enabled":false,"reason":"x"}`,
			http.StatusBadRequest, "invalid_request", true},
		"a provider outside the five": {&fakeRateStore{},
			`{"code":"btc","provider":"binance","enabled":false,"reason":"x"}`,
			http.StatusBadRequest, "invalid_request", false},
		"unmapped provider": {&fakeRateStore{setErr: fmt.Errorf("lookup: %w", rates.ErrUnmappedProvider)},
			`{"code":"btc","provider":"bitfinex","enabled":false,"reason":"x"}`,
			http.StatusNotFound, "resource_not_found", true},
		"missing enabled": {&fakeRateStore{},
			`{"code":"btc","provider":"gemini","reason":"x"}`,
			http.StatusBadRequest, "invalid_request", false},
		"missing reason": {&fakeRateStore{},
			`{"code":"btc","provider":"gemini","enabled":true}`,
			http.StatusBadRequest, "invalid_request", false},
		"blank reason": {&fakeRateStore{},
			`{"code":"btc","provider":"gemini","enabled":true,"reason":"   "}`,
			http.StatusBadRequest, "invalid_request", false},
		"control character in reason": {&fakeRateStore{},
			`{"code":"btc","provider":"gemini","enabled":true,"reason":"a\u0007b"}`,
			http.StatusBadRequest, "invalid_request", false},
		"line separator in reason": {&fakeRateStore{},
			`{"code":"btc","provider":"gemini","enabled":true,"reason":"a\u2028b"}`,
			http.StatusBadRequest, "invalid_request", false},
		"only a braille blank as reason": {&fakeRateStore{},
			`{"code":"btc","provider":"gemini","enabled":true,"reason":"\u2800"}`,
			http.StatusBadRequest, "invalid_request", false},
		"invalid coin code": {&fakeRateStore{},
			`{"code":"b tc","provider":"gemini","enabled":true,"reason":"x"}`,
			http.StatusBadRequest, "invalid_request", false},
		"unknown field": {&fakeRateStore{},
			`{"code":"btc","provider":"gemini","enabled":true,"reason":"x","force":true}`,
			http.StatusBadRequest, "invalid_request", false},
		"truncated body": {&fakeRateStore{}, `{"code":`,
			http.StatusBadRequest, "invalid_request", false},
		"trailing value": {&fakeRateStore{},
			`{"code":"btc","provider":"gemini","enabled":true,"reason":"x"} []`,
			http.StatusBadRequest, "invalid_request", false},
		"no console audit event": {&fakeRateStore{},
			`{"code":"btc","provider":"gemini","enabled":true,"reason":"x",` +
				`"console_audit_event_id":"00000000-0000-0000-0000-000000000000"}`,
			http.StatusBadRequest, "invalid_request", false},
		"store unavailable": {nil,
			`{"code":"btc","provider":"gemini","enabled":true,"reason":"x"}`,
			http.StatusServiceUnavailable, "rates_unavailable", false},
		"store failure": {&fakeRateStore{setErr: errors.New("database failure")},
			`{"code":"btc","provider":"gemini","enabled":true,"reason":"x"}`,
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
