package rates

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type providerRoundTripFunc func(*http.Request) (*http.Response, error)

func (f providerRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func providerResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func providerTestAssets(provider string) []Asset {
	rows := []struct{ code, symbol, kraken, bitfinex, pair, btse string }{
		{"btc", "BTC", "XXBTZUSD", "tBTCUSD", "btcusd", "BTC-USD"},
		{"trx", "TRX", "TRXUSD", "tTRXUSD", "trxusd", "TRX-USD"},
		{"eth", "ETH", "XETHZUSD", "tETHUSD", "ethusd", "ETH-USD"},
		{"bnb", "BNB", "BNBUSD", "", "bnbusd", "BNB-USD"},
		{"sol", "SOL", "SOLUSD", "tSOLUSD", "solusd", "SOL-USD"},
		{"doge", "DOGE", "XDGUSD", "tDOGE:USD", "dogeusd", "DOGE-USD"},
		{"usdt", "USDT", "USDTZUSD", "tUSTUSD", "usdtusd", ""},
		{"usdc", "USDC", "USDCUSD", "tUDCUSD", "usdcusd", ""},
	}
	var assets []Asset
	for _, row := range rows {
		instrument := row.kraken
		switch provider {
		case "bitfinex":
			instrument = row.bitfinex
		case "bitstamp", "gemini":
			instrument = row.pair
		case "btse":
			instrument = row.btse
		}
		if instrument != "" {
			assets = append(assets, Asset{CoinCode: row.code, Symbol: row.symbol, Instrument: instrument})
		}
	}
	return assets
}

// Each venue's live JSON shape, an older trade behind the newest; the prices differ so the wrong adapter cannot pass.
// BTSE's (2026-11-26) has numbers, not strings, and milliseconds.
func btseTrade(symbol string, milliseconds int64, price string) string {
	return fmt.Sprintf(`[{"price":%s,"size":3,"side":"SELL","symbol":"%s","serialId":47077560,"timestamp":%d},`+
		`{"price":60700.5,"size":3,"side":"SELL","symbol":"%[2]s","serialId":47077559,"timestamp":%d}]`,
		price, symbol, milliseconds, milliseconds-30_000)
}

func bitstampTrade(seconds int64) string {
	return fmt.Sprintf(`[{"amount":"0.00006337","date":"%d","price":"79666.512345678901234567","tid":"630727947","type":"0"},`+
		`{"amount":"0.5","date":"%d","price":"79600.01","tid":"630727900","type":"1"}]`, seconds, seconds-30)
}

func geminiTrade(milliseconds int64) string {
	return fmt.Sprintf(`[{"timestamp":%d,"timestampms":%d,"tid":2840141024932275,`+
		`"price":"79682.392345678901234567","amount":"0.00125482","exchange":"gemini","type":"buy"},`+
		`{"timestampms":%d,"price":"79600.01"}]`, milliseconds/1000, milliseconds, milliseconds-30_000)
}

// Every coin of a venue's list is asked for once, with the venue's own request, and read at its exact price and time.
// The times have a remainder: truncating it, or reading milliseconds as seconds, lands elsewhere.
func TestEachProviderReadsTheNewestTradeOfEveryPairExactly(t *testing.T) {
	seconds := time.Now().Add(-90 * time.Second).Unix()
	milliseconds := seconds*1000 + 386
	for _, venue := range []struct {
		construct func(*http.Client) Provider
		request   string
		answer    func(instrument string) string
		price     string
		traded    time.Time
	}{
		{NewKrakenProvider, "https://api.kraken.com/0/public/Trades?count=1&pair=%s", func(pair string) string {
			return fmt.Sprintf(`{"error":[],"result":{"%s":[["0.998765432109876543","1.1",%d.123456789,"b","l","",1]],"last":"999"}}`,
				pair, seconds)
		}, "0.998765432109876543", time.Unix(seconds, 123456789)},
		{NewBitfinexProvider, "https://api-pub.bitfinex.com/v2/trades/%s/hist?limit=1&sort=-1", func(string) string {
			return fmt.Sprintf(`[[1969273097,%d,197.8,0.997654321098765432]]`, milliseconds)
		}, "0.997654321098765432", time.UnixMilli(milliseconds)},
		{NewBitstampProvider, "https://www.bitstamp.net/api/v2/transactions/%s/?time=hour", func(string) string {
			return bitstampTrade(seconds)
		}, "79666.512345678901234567", time.Unix(seconds, 0)},
		{NewGeminiProvider, "https://api.gemini.com/v1/trades/%s?limit_trades=1", func(string) string {
			return geminiTrade(milliseconds)
		}, "79682.392345678901234567", time.UnixMilli(milliseconds)},
		{NewBTSEProvider, "https://api.btse.com/spot/api/v3.2/trades?count=1&symbol=%s", func(symbol string) string {
			return btseTrade(symbol, milliseconds, "60712.759080441234567891")
		}, "60712.759080441234567891", time.UnixMilli(milliseconds)},
	} {
		name := venue.construct(nil).Name()
		t.Run(name, func(t *testing.T) {
			assets := providerTestAssets(name)
			requests := 0
			client := &http.Client{Transport: providerRoundTripFunc(func(request *http.Request) (*http.Response, error) {
				if requests == len(assets) || request.URL.String() != fmt.Sprintf(venue.request, assets[requests].Instrument) {
					t.Fatalf("unexpected request %d: %s", requests, request.URL)
				}
				requests++
				return providerResponse(venue.answer(assets[requests-1].Instrument)), nil
			})}
			before := time.Now().UTC()
			observations, err := venue.construct(client).Fetch(context.Background(), assets)
			if err != nil || len(observations) != len(assets) || requests != len(assets) {
				t.Fatalf("results=%d requests=%d of %d error=%v", len(observations), requests, len(assets), err)
			}
			for i, observation := range observations {
				if observation.Provider != name || observation.CoinCode != assets[i].CoinCode ||
					observation.Instrument != assets[i].Instrument || observation.Price.String() != venue.price ||
					observation.SourceUpdatedAt == nil || !observation.SourceUpdatedAt.Equal(venue.traded) ||
					observation.ReceivedAt.Before(before) {
					t.Fatalf("incorrect observation of %+v: %+v", assets[i], observation)
				}
			}
		})
	}
}

func TestBTSERefusesAnotherMarketsTradeAndMalformedOnes(t *testing.T) {
	recent := time.Now().Add(-time.Minute).UnixMilli()
	for name, body := range map[string]string{
		"another market":  btseTrade("ETH-USD", recent, "1701.85740283"),
		"no symbol":       fmt.Sprintf(`[{"price":60712.7,"timestamp":%d}]`, recent),
		"fractional time": fmt.Sprintf(`[{"price":60712.7,"symbol":"BTC-USD","timestamp":%d.5}]`, recent),
		"quoted time":     fmt.Sprintf(`[{"price":60712.7,"symbol":"BTC-USD","timestamp":"%d"}]`, recent),
		"future trade":    btseTrade("BTC-USD", time.Now().Add(time.Hour).UnixMilli(), "60712.7"),
		"zero price":      btseTrade("BTC-USD", recent, "0"),
		"negative price":  btseTrade("BTC-USD", recent, "-4"),
		"huge exponent":   btseTrade("BTC-USD", recent, "1e999999999"),
		"null price":      btseTrade("BTC-USD", recent, "null"),
		"invalid JSON":    `[{"price":60712.7,`,
		"an error object": `{"code":-7006,"msg":"BADREQUEST: Coin pair does not exist","success":false}`,
		"oversized":       strings.Repeat(" ", (1<<20)+1) + btseTrade("BTC-USD", recent, "60712.7"),
	} {
		t.Run(name, func(t *testing.T) {
			client := &http.Client{Transport: providerRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return providerResponse(body), nil
			})}
			observations, err := NewBTSEProvider(client).Fetch(context.Background(), providerTestAssets("btse")[:1])
			var providerErr *ProviderError
			if len(observations) != 0 || !errors.As(err, &providerErr) || providerErr.Code != "invalid_response" {
				t.Fatalf("accepted %s: %v, %v", name, observations, err)
			}
		})
	}
	// A market quiet for three days answers empty: no observation and no failure.
	client := &http.Client{Transport: providerRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return providerResponse(`[]`), nil
	})}
	if observations, err := NewBTSEProvider(client).Fetch(context.Background(), providerTestAssets("btse")[:1]); err != nil ||
		len(observations) != 0 {
		t.Fatalf("a dormant BTSE market = %v, %v", observations, err)
	}
}

func TestProviderThrottlingStopsRequestsAndSanitizesError(t *testing.T) {
	for _, constructor := range []func(*http.Client) Provider{NewKrakenProvider, NewBitfinexProvider, NewBitstampProvider, NewGeminiProvider, NewBTSEProvider} {
		requests := 0
		client := &http.Client{Transport: providerRoundTripFunc(func(*http.Request) (*http.Response, error) {
			requests++
			response := providerResponse(`{"error":"secret injected from provider"}`)
			response.StatusCode = http.StatusTooManyRequests
			response.Header.Set("Retry-After", "120")
			return response, nil
		})}
		provider := constructor(client)
		observations, err := provider.Fetch(context.Background(), providerTestAssets(provider.Name()))
		var providerErr *ProviderError
		if len(observations) != 0 || requests != 1 || !errors.As(err, &providerErr) ||
			providerErr.Code != "rate_limited" || providerErr.RetryAfter != 2*time.Minute || strings.Contains(err.Error(), "secret") {
			t.Fatalf("incorrect throttling: requests=%d observations=%v err=%v", requests, observations, err)
		}
	}
	client := &http.Client{Transport: providerRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("secret credential in transport error")
	})}
	_, err := NewBTSEProvider(client).Fetch(context.Background(), providerTestAssets("btse"))
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("unsanitized transport error: %v", err)
	}
}

func TestProviderNilClientAndCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, provider := range []Provider{NewKrakenProvider(nil), NewBitfinexProvider(nil), NewBitstampProvider(nil), NewGeminiProvider(nil), NewBTSEProvider(nil)} {
		var providerErr *ProviderError
		if observations, err := provider.Fetch(ctx, providerTestAssets(provider.Name())); !errors.As(err, &providerErr) ||
			providerErr.Code != "unavailable" || len(observations) != 0 {
			t.Fatalf("expected unavailable, got %v %v", observations, err)
		}
	}
	client := &http.Client{Transport: providerRoundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("cancelled Fetch made a request")
		return nil, nil
	})}
	for _, provider := range []Provider{NewKrakenProvider(client), NewBitfinexProvider(client), NewBitstampProvider(client), NewGeminiProvider(client), NewBTSEProvider(client)} {
		var providerErr *ProviderError
		if _, err := provider.Fetch(ctx, providerTestAssets(provider.Name())); !errors.As(err, &providerErr) ||
			providerErr.Code != "unavailable" {
			t.Fatalf("cancelled Fetch = %v, want unavailable", err)
		}
	}
}

func TestKrakenProviderKeepsValidPartialResults(t *testing.T) {
	stamp := time.Now().Add(-time.Minute).Unix()
	requests := 0
	client := &http.Client{Transport: providerRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		requests++
		if request.URL.Query().Get("pair") == "XXBTZUSD" {
			return providerResponse(fmt.Sprintf(`{"error":[],"result":{"XXBTZUSD":[["79000","1",%d]]}}`, stamp)), nil
		}
		// A plausible price under the wrong pair must not become evidence for the requested asset.
		return providerResponse(fmt.Sprintf(`{"error":[],"result":{"BTCUSDT":[["1","1",%d]]}}`, stamp)), nil
	})}
	observations, err := NewKrakenProvider(client).Fetch(context.Background(), providerTestAssets("kraken"))
	if err == nil || requests != 8 || len(observations) != 1 || observations[0].CoinCode != "btc" {
		t.Fatalf("incorrect partial results: %v, error=%v, requests=%d", observations, err, requests)
	}
}

func TestBitfinexProviderRejectsFutureTradeAndEmptyMarket(t *testing.T) {
	for _, body := range []string{`[]`, fmt.Sprintf(`[[1,%d,1,1]]`, time.Now().Add(time.Hour).UnixMilli()), `[[1,0,1,1]]`, `[[1,"1788689831000",1,1]]`} {
		client := &http.Client{Transport: providerRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return providerResponse(body), nil
		})}
		observations, err := NewBitfinexProvider(client).Fetch(context.Background(), providerTestAssets("bitfinex"))
		if err == nil || len(observations) != 0 {
			t.Fatalf("accepted invalid trade %s: %v, %v", body, observations, err)
		}
	}
}

func TestProvidersRejectMalformedMappingsBeforeHTTP(t *testing.T) {
	client := &http.Client{Transport: providerRoundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("invalid mapping made an HTTP request")
		return nil, nil
	})}
	providers := []Provider{NewKrakenProvider(client), NewBitfinexProvider(client), NewBitstampProvider(client), NewGeminiProvider(client), NewBTSEProvider(client)}
	for _, provider := range providers {
		for _, instrument := range []string{"", "../BTCUSD", "BTCUSD&pair=ETHUSD", "BTCUSDT", "tBTCUSDT", "btcusdt", "btc/usd", "BTC/USD", "BTC-USDT", "btc-usd", "https://evil.example/USD", "BTCUSD%00", strings.Repeat("A", 65)} {
			observations, err := provider.Fetch(context.Background(), []Asset{{CoinCode: "btc", Symbol: "BTC", Instrument: instrument}})
			var providerErr *ProviderError
			if len(observations) != 0 || !errors.As(err, &providerErr) || providerErr.Code != "invalid_mapping" {
				t.Fatalf("%s accepted %q: %v, %v", provider.Name(), instrument, observations, err)
			}
		}
		asset := providerTestAssets(provider.Name())[0]
		if _, err := provider.Fetch(context.Background(), []Asset{asset, asset}); err == nil {
			t.Fatal("duplicate mapping accepted")
		}
		if observations, err := provider.Fetch(context.Background(), nil); err != nil || len(observations) != 0 {
			t.Fatalf("empty registry must be an empty success: %v %v", observations, err)
		}
	}
}

// One shared filter: a bad code, instrument or duplicate is dropped and named, and the good coin is still priced.
func TestProvidersIsolateMappingErrors(t *testing.T) {
	requests := 0
	client := &http.Client{Transport: providerRoundTripFunc(func(*http.Request) (*http.Response, error) {
		requests++
		return providerResponse(btseTrade("LTC-USD", time.Now().Add(-time.Minute).UnixMilli(), "123.456")), nil
	})}
	fixtures := providerTestAssets("btse")
	duplicateCode := fixtures[0]
	duplicateCode.Instrument = fixtures[1].Instrument
	duplicateInstrument := fixtures[2]
	duplicateInstrument.CoinCode = "ambiguous-eth"
	observations, err := NewBTSEProvider(client).Fetch(context.Background(), []Asset{
		{CoinCode: "ltc", Symbol: "LTC", Instrument: "LTC-USD"},
		{CoinCode: "typo", Symbol: "TYPO", Instrument: "../bad-mapping"},
		{CoinCode: "two,codes", Symbol: "TWO", Instrument: "TWO-USD"},
		{CoinCode: "not-utf8-\xff", Symbol: "NOT", Instrument: "NOT-USD"},
		fixtures[0], duplicateCode, fixtures[2], duplicateInstrument,
	})
	var providerErr *ProviderError
	if requests != 1 || len(observations) != 1 || observations[0].CoinCode != "ltc" ||
		!errors.As(err, &providerErr) || providerErr.Code != "invalid_mapping" {
		t.Fatalf("mapping errors blocked or contaminated LTC: requests=%d observations=%v err=%v", requests, observations, err)
	}
}

func TestTradeTimestampAndRetryAfterBounds(t *testing.T) {
	for _, value := range []string{`null`, `"1788689831"`, `-1`, `9999999999999999999999`, `1788689831.1234567890`, `1788689831.e9`} {
		if _, err := tradeTimestamp([]byte(value), false); err == nil {
			t.Fatalf("accepted invalid epoch %s", value)
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	if providerRetryAfter(now.Add(time.Minute).Format(http.TimeFormat), now) != time.Minute ||
		providerRetryAfter("999999999", now) != 24*time.Hour || providerRetryAfter("-1", now) != 0 ||
		providerRetryAfter("invalid", now) != 0 {
		t.Fatal("incorrect Retry-After bounds")
	}
	// Unquote at Bitstamp's call site only: the loose form must not reach Kraken or Bitfinex.
	if unquoteJSONString([]byte(`1788689831`)) != nil || unquoteJSONString([]byte(`null`)) != nil ||
		unquoteJSONString(nil) != nil || string(unquoteJSONString([]byte(`"1788689831"`))) != "1788689831" {
		t.Fatal("unquoteJSONString does not require a JSON string")
	}
}

func TestDormantMarketsYieldNoObservationAndAreNotFailures(t *testing.T) {
	seconds := time.Now().Add(-90 * time.Second).Unix()
	stale := time.Now().Add(-21 * time.Hour)
	requests := 0
	bitstamp := &http.Client{Transport: providerRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		requests++
		if strings.Contains(request.URL.Path, "trxusd") {
			return providerResponse(`[]`), nil
		}
		return providerResponse(bitstampTrade(seconds)), nil
	})}
	observations, err := NewBitstampProvider(bitstamp).Fetch(context.Background(), providerTestAssets("bitstamp"))
	if err != nil || requests != 8 || len(observations) != 7 {
		t.Fatalf("dormant pair reported as a failure: results=%d requests=%d error=%v", len(observations), requests, err)
	}
	for _, observation := range observations {
		if observation.CoinCode == "trx" {
			t.Fatalf("an empty trade array became evidence: %+v", observation)
		}
	}

	gemini := &http.Client{Transport: providerRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if strings.Contains(request.URL.Path, "trxusd") {
			return providerResponse(geminiTrade(stale.UnixMilli())), nil
		}
		return providerResponse(geminiTrade(time.Now().Add(-time.Minute).UnixMilli())), nil
	})}
	observations, err = NewGeminiProvider(gemini).Fetch(context.Background(), providerTestAssets("gemini"))
	if err != nil || len(observations) != 8 {
		t.Fatalf("thin market rejected: results=%d error=%v", len(observations), err)
	}
	for _, observation := range observations {
		if observation.CoinCode != "trx" {
			continue
		}
		if observation.SourceUpdatedAt == nil || observation.SourceUpdatedAt.Sub(stale).Abs() > time.Second {
			t.Fatalf("a 21-hour-old trade was recorded as current: %+v", observation)
		}
	}
}

func TestBitstampAndGeminiRejectMalformedTrades(t *testing.T) {
	recent := time.Now().Add(-time.Minute)
	tests := []struct {
		name, provider, body string
	}{
		{"bitstamp bare seconds", "bitstamp", fmt.Sprintf(`[{"date":%d,"price":"79666.51"}]`, recent.Unix())},
		{"bitstamp non-numeric price", "bitstamp", fmt.Sprintf(`[{"date":"%d","price":"seventy nine thousand"}]`, recent.Unix())},
		{"bitstamp missing price", "bitstamp", fmt.Sprintf(`[{"date":"%d"}]`, recent.Unix())},
		{"bitstamp missing date", "bitstamp", `[{"price":"79666.51"}]`},
		{"bitstamp future trade", "bitstamp", fmt.Sprintf(`[{"date":"%d","price":"79666.51"}]`, time.Now().Add(time.Hour).Unix())},
		{"gemini quoted milliseconds", "gemini", fmt.Sprintf(`[{"timestampms":"%d","price":"79682.39"}]`, recent.UnixMilli())},
		{"gemini non-numeric price", "gemini", fmt.Sprintf(`[{"timestampms":%d,"price":"1,234.5"}]`, recent.UnixMilli())},
		{"gemini null price", "gemini", fmt.Sprintf(`[{"timestampms":%d,"price":null}]`, recent.UnixMilli())},
		{"gemini zero timestamp", "gemini", `[{"timestampms":0,"price":"79682.39"}]`},
		{"gemini future trade", "gemini", fmt.Sprintf(`[{"timestampms":%d,"price":"79682.39"}]`, time.Now().Add(time.Hour).UnixMilli())},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := &http.Client{Transport: providerRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return providerResponse(test.body), nil
			})}
			provider := NewBitstampProvider(client)
			if test.provider == "gemini" {
				provider = NewGeminiProvider(client)
			}
			observations, err := provider.Fetch(context.Background(), providerTestAssets(test.provider)[:1])
			var providerErr *ProviderError
			if len(observations) != 0 || !errors.As(err, &providerErr) || providerErr.Code != "invalid_response" {
				t.Fatalf("accepted %s: %v, %v", test.name, observations, err)
			}
		})
	}
}

func TestUnknownProviderFailsClosedInsteadOfFallingThroughToAVenue(t *testing.T) {
	client := &http.Client{Transport: providerRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		t.Fatalf("an unknown provider reached %s", request.URL)
		return nil, nil
	})}
	unknown := &httpRateProvider{name: "binance", client: client}
	asset := Asset{CoinCode: "btc", Symbol: "BTC", Instrument: "btcusd"}
	if _, err := unknown.fetchTrade(context.Background(), asset); err == nil {
		t.Fatal("the fetch dispatch accepted an unknown provider")
	}
	observations, err := unknown.Fetch(context.Background(), []Asset{asset})
	var providerErr *ProviderError
	if len(observations) != 0 || !errors.As(err, &providerErr) || providerErr.Code != "invalid_mapping" {
		t.Fatalf("Fetch accepted an unknown provider: %v, %v", observations, err)
	}
	if providerBatchLimit("binance") != 0 {
		t.Fatal("an unknown provider was given a batch of coins to poll")
	}
	if _, err := providerInterval("binance"); err == nil {
		t.Fatal("an unknown provider was given a polling cadence")
	}
}

func TestBitstampAndGeminiRefuseOversizedBatchesBeforeHTTP(t *testing.T) {
	client := &http.Client{Transport: providerRoundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("an oversized batch made an HTTP request")
		return nil, nil
	})}
	for _, provider := range []Provider{NewBitstampProvider(client), NewGeminiProvider(client)} {
		assets := append(providerTestAssets(provider.Name()), Asset{CoinCode: "ltc", Symbol: "LTC", Instrument: "ltcusd"})
		if providerBatchLimit(provider.Name()) != 8 || len(assets) != 9 {
			t.Fatalf("%s batch limit is not the 8 this test assumes", provider.Name())
		}
		observations, err := provider.Fetch(context.Background(), assets)
		var providerErr *ProviderError
		if len(observations) != 0 || !errors.As(err, &providerErr) || providerErr.Code != "invalid_mapping" {
			t.Fatalf("%s accepted an oversized batch: %v, %v", provider.Name(), observations, err)
		}
	}
}
