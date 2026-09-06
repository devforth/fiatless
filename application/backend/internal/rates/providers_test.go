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

// These are fixture registry rows, not a runtime supported-asset list.
func providerTestAssets(provider string) []Asset {
	rows := []struct{ code, symbol, kraken, bitfinex, coinranking string }{
		{"btc", "BTC", "XXBTZUSD", "tBTCUSD", "Qwsogvtv82FCd"},
		{"trx", "TRX", "TRXUSD", "tTRXUSD", "qUhEFk1I61atv"},
		{"eth", "ETH", "XETHZUSD", "tETHUSD", "razxDUgYGNAdQ"},
		{"bnb", "BNB", "BNBUSD", "", "WcwrkfNI4FUAe"},
		{"sol", "SOL", "SOLUSD", "tSOLUSD", "zNZHO_Sjf"},
		{"xrp", "XRP", "XXRPZUSD", "tXRPUSD", "-l8Mn2pVlRs-p"},
		{"usdt", "USDT", "USDTZUSD", "tUSTUSD", "HIVsRcGKkPFtW"},
		{"usdc", "USDC", "USDCUSD", "tUDCUSD", "aKzUVe4Hh_CON"},
	}
	var assets []Asset
	for _, row := range rows {
		instrument := row.kraken
		if provider == "bitfinex" {
			instrument = row.bitfinex
		} else if provider == "coinranking" {
			instrument = row.coinranking
		}
		if instrument != "" {
			assets = append(assets, Asset{CoinCode: row.code, Symbol: row.symbol, Instrument: instrument})
		}
	}
	return assets
}

func TestKrakenProviderUsesUSDTradesAndExactTimestamp(t *testing.T) {
	keys := map[string]string{
		"XXBTZUSD": "XXBTZUSD", "TRXUSD": "TRXUSD", "XETHZUSD": "XETHZUSD", "BNBUSD": "BNBUSD",
		"SOLUSD": "SOLUSD", "XXRPZUSD": "XXRPZUSD", "USDTZUSD": "USDTZUSD", "USDCUSD": "USDCUSD",
	}
	seen := map[string]bool{}
	stamp := time.Now().Add(-time.Minute).Unix()
	client := &http.Client{Transport: providerRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		pair := request.URL.Query().Get("pair")
		key, exists := keys[pair]
		if request.URL.Host != "api.kraken.com" || request.URL.Path != "/0/public/Trades" ||
			request.URL.Query().Get("count") != "1" || !exists || seen[pair] {
			t.Fatalf("unexpected Kraken request: %s", request.URL)
		}
		seen[pair] = true
		return providerResponse(fmt.Sprintf(`{"error":[],"result":{"%s":[["0.998765432109876543","1.1",%d.123456789,"b","l","",1]],"last":"999"}}`, key, stamp)), nil
	})}
	before := time.Now().UTC()
	observations, err := NewKrakenProvider(client).Fetch(context.Background(), providerTestAssets("kraken"))
	if err != nil || len(observations) != 8 || len(seen) != 8 {
		t.Fatalf("Kraken results=%d requests=%d error=%v", len(observations), len(seen), err)
	}
	for _, observation := range observations {
		if observation.Provider != "kraken" || observation.QuoteCurrency != "USD" ||
			observation.Price.String() != "0.998765432109876543" || observation.SourceUpdatedAt == nil ||
			!observation.SourceUpdatedAt.Equal(time.Unix(stamp, 123456789)) || observation.ReceivedAt.Before(before) {
			t.Fatalf("incorrect observation: %+v", observation)
		}
	}
}

func TestBitfinexProviderPreservesNumericPricesAndStablecoinMappings(t *testing.T) {
	want := map[string]string{"tBTCUSD": "btc", "tTRXUSD": "trx", "tETHUSD": "eth", "tSOLUSD": "sol", "tXRPUSD": "xrp", "tUSTUSD": "usdt", "tUDCUSD": "usdc"}
	stamp := time.Now().Add(-time.Minute).UnixMilli()
	requests := 0
	client := &http.Client{Transport: providerRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		requests++
		pair := strings.TrimSuffix(strings.TrimPrefix(request.URL.Path, "/v2/trades/"), "/hist")
		if request.URL.Host != "api-pub.bitfinex.com" || want[pair] == "" ||
			request.URL.Query().Get("limit") != "1" || request.URL.Query().Get("sort") != "-1" {
			t.Fatalf("unexpected Bitfinex request: %s", request.URL)
		}
		return providerResponse(fmt.Sprintf(`[[1969273097,%d,197.8,0.998765432109876543]]`, stamp)), nil
	})}
	observations, err := NewBitfinexProvider(client).Fetch(context.Background(), providerTestAssets("bitfinex"))
	if err != nil || len(observations) != 7 || requests != 7 {
		t.Fatalf("Bitfinex results=%d requests=%d error=%v", len(observations), requests, err)
	}
	for _, observation := range observations {
		if observation.CoinCode != want[observation.Instrument] || observation.Provider != "bitfinex" || observation.QuoteCurrency != "USD" ||
			observation.Price.String() != "0.998765432109876543" || observation.SourceUpdatedAt == nil ||
			!observation.SourceUpdatedAt.Equal(time.UnixMilli(stamp)) {
			t.Fatalf("incorrect observation: %+v", observation)
		}
	}
}

const coinrankingBatch = `{"status":"success","data":{"coins":[
{"uuid":"Qwsogvtv82FCd","symbol":"BTC","price":"79000.123456789012345678","listedAt":1300000000},
{"uuid":"qUhEFk1I61atv","symbol":"TRX","price":"0.334"},
{"uuid":"razxDUgYGNAdQ","symbol":"ETH","price":"2500"},
{"uuid":"WcwrkfNI4FUAe","symbol":"BNB","price":"757"},
{"uuid":"zNZHO_Sjf","symbol":"SOL","price":"106"},
{"uuid":"-l8Mn2pVlRs-p","symbol":"XRP","price":"1.42"},
{"uuid":"HIVsRcGKkPFtW","symbol":"USDT","price":"0.998"},
{"uuid":"aKzUVe4Hh_CON","symbol":"USDC","price":"1.002"}]}}`

func TestCoinrankingProviderBatchesImmutableIDsAndKeepsUnknownFreshness(t *testing.T) {
	requests := 0
	client := &http.Client{Transport: providerRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		requests++
		query := request.URL.Query()
		if request.URL.Host != "api.coinranking.com" || request.URL.Path != "/v2/coins" ||
			query.Get("referenceCurrencyUuid") != "yhjMzLPhuIDl" || len(query["uuids[]"]) != 8 ||
			request.Header.Get("x-access-token") != "test-secret" || strings.Contains(request.URL.String(), "test-secret") {
			t.Fatalf("incorrect batch request")
		}
		return providerResponse(coinrankingBatch), nil
	})}
	observations, err := NewCoinrankingProvider(client, "test-secret").Fetch(context.Background(), providerTestAssets("coinranking"))
	if err != nil || requests != 1 || len(observations) != 8 {
		t.Fatalf("batch results=%d requests=%d error=%v", len(observations), requests, err)
	}
	for _, observation := range observations {
		if observation.Provider != "coinranking" || observation.QuoteCurrency != "USD" || observation.SourceUpdatedAt != nil {
			t.Fatalf("unknown source age was fabricated: %+v", observation)
		}
		if observation.CoinCode == "btc" && observation.Price.String() != "79000.123456789012345678" {
			t.Fatalf("price lost precision: %s", observation.Price)
		}
	}
}

func TestProviderThrottlingStopsRequestsAndSanitizesError(t *testing.T) {
	for _, constructor := range []func(*http.Client) Provider{NewKrakenProvider, NewBitfinexProvider} {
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
	_, err := NewCoinrankingProvider(client, "key").Fetch(context.Background(), providerTestAssets("coinranking"))
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("unsanitized transport error: %v", err)
	}
}

func TestProviderRejectsUntrustedResponses(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"wrong immutable ID", strings.Replace(coinrankingBatch, "Qwsogvtv82FCd", "fake-btc", 1)},
		{"symbol mismatch", strings.Replace(coinrankingBatch, `"symbol":"BTC"`, `"symbol":"USDT"`, 1)},
		{"huge exponent", strings.Replace(coinrankingBatch, "79000.123456789012345678", "1e999999999", 1)},
		{"zero", strings.Replace(coinrankingBatch, "79000.123456789012345678", "0", 1)},
		{"negative", strings.Replace(coinrankingBatch, "79000.123456789012345678", "-4", 1)},
		{"null", strings.Replace(coinrankingBatch, `"79000.123456789012345678"`, "null", 1)},
		{"nonfinite", strings.Replace(coinrankingBatch, "79000.123456789012345678", "NaN", 1)},
		{"oversized", strings.Repeat(" ", (1<<20)+1) + coinrankingBatch},
		{"invalid JSON", `{"status":"success"`},
		{"empty", `{"status":"success","data":{"coins":[]}}`},
		{"API error", `{"status":"fail","message":"do not echo me"}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := &http.Client{Transport: providerRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return providerResponse(test.body), nil
			})}
			observations, err := NewCoinrankingProvider(client, "key").Fetch(context.Background(), providerTestAssets("coinranking"))
			if err == nil {
				t.Fatalf("accepted invalid response: %v", observations)
			}
			for _, observation := range observations {
				if observation.CoinCode == "btc" {
					t.Fatalf("accepted invalid BTC observation: %+v", observation)
				}
			}
		})
	}
}

func TestProviderNilClientMissingKeyAndCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, provider := range []Provider{NewKrakenProvider(nil), NewBitfinexProvider(nil), NewCoinrankingProvider(nil, "key"), NewCoinrankingProvider(http.DefaultClient, "")} {
		if observations, err := provider.Fetch(ctx, providerTestAssets(provider.Name())); err == nil || len(observations) != 0 {
			t.Fatalf("expected unavailable, got %v %v", observations, err)
		}
	}
	client := &http.Client{Transport: providerRoundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("cancelled Fetch made a request")
		return nil, nil
	})}
	for _, provider := range []Provider{NewKrakenProvider(client), NewBitfinexProvider(client), NewCoinrankingProvider(client, "key")} {
		if _, err := provider.Fetch(ctx, providerTestAssets(provider.Name())); err == nil {
			t.Fatal("cancelled Fetch succeeded")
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
		// A successful HTTP status and a plausible price under the wrong pair
		// must not become evidence for the requested asset.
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

func TestProvidersFetchNewCoinsFromSuppliedRegistry(t *testing.T) {
	stamp := time.Now().Add(-time.Minute).Unix()
	tests := []struct {
		name   string
		assets []Asset
	}{
		{"kraken", []Asset{{CoinCode: "ltc", Symbol: "LTC", Instrument: "XLTCZUSD"}, {CoinCode: "doge", Symbol: "DOGE", Instrument: "XDGUSD"}}},
		{"bitfinex", []Asset{{CoinCode: "ltc", Symbol: "LTC", Instrument: "tLTCUSD"}, {CoinCode: "doge", Symbol: "DOGE", Instrument: "tDOGE:USD"}}},
		{"coinranking", []Asset{{CoinCode: "ltc", Symbol: "LTC", Instrument: "ltc-registry-id"}, {CoinCode: "doge", Symbol: "DOGE", Instrument: "doge-registry-id"}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			requests := 0
			client := &http.Client{Transport: providerRoundTripFunc(func(request *http.Request) (*http.Response, error) {
				requests++
				switch test.name {
				case "kraken":
					instrument := request.URL.Query().Get("pair")
					if instrument != test.assets[requests-1].Instrument {
						t.Fatalf("unexpected registry mapping: %s", instrument)
					}
					return providerResponse(fmt.Sprintf(`{"error":[],"result":{"%s":[["123.456","1",%d.456]]}}`, instrument, stamp)), nil
				case "bitfinex":
					if request.URL.Path != "/v2/trades/"+test.assets[requests-1].Instrument+"/hist" {
						t.Fatalf("unexpected registry mapping: %s", request.URL)
					}
					return providerResponse(fmt.Sprintf(`[[1,%d,1,123.456]]`, stamp*1000)), nil
				default:
					ids := request.URL.Query()["uuids[]"]
					if len(ids) != 2 || ids[0] != "ltc-registry-id" || ids[1] != "doge-registry-id" {
						t.Fatalf("requested unsupplied assets: %v", ids)
					}
					return providerResponse(`{"status":"success","data":{"coins":[{"uuid":"ltc-registry-id","symbol":"LTC","price":"123.456"},{"uuid":"doge-registry-id","symbol":"DOGE","price":"123.456"}]}}`), nil
				}
			})}
			var provider Provider = NewKrakenProvider(client)
			if test.name == "bitfinex" {
				provider = NewBitfinexProvider(client)
			} else if test.name == "coinranking" {
				provider = NewCoinrankingProvider(client, "key")
			}
			observations, err := provider.Fetch(context.Background(), test.assets)
			wantRequests := 2
			if test.name == "coinranking" {
				wantRequests = 1
			}
			if err != nil || len(observations) != 2 || requests != wantRequests {
				t.Fatalf("dynamic results=%v requests=%d error=%v", observations, requests, err)
			}
			for i, observation := range observations {
				if observation.CoinCode != test.assets[i].CoinCode || observation.Instrument != test.assets[i].Instrument ||
					observation.Price.String() != "123.456" || (observation.SourceUpdatedAt == nil) != (test.name == "coinranking") {
					t.Fatalf("incorrect dynamic observation: %+v", observation)
				}
			}
		})
	}
}

func TestProvidersRejectMalformedMappingsBeforeHTTP(t *testing.T) {
	client := &http.Client{Transport: providerRoundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("invalid mapping made an HTTP request")
		return nil, nil
	})}
	providers := []Provider{NewKrakenProvider(client), NewBitfinexProvider(client), NewCoinrankingProvider(client, "key")}
	for _, provider := range providers {
		for _, instrument := range []string{"", "../BTCUSD", "BTCUSD&pair=ETHUSD", "BTCUSDT", "tBTCUSDT", "BTC/USD", "https://evil.example/USD", "BTCUSD%00", strings.Repeat("A", 65)} {
			if provider.Name() == "coinranking" && (instrument == "BTCUSDT" || instrument == "tBTCUSDT") {
				continue // These are syntactically valid opaque IDs, not pairs.
			}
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

func TestProvidersIsolateMappingErrors(t *testing.T) {
	stamp := time.Now().Add(-time.Minute).Unix()
	for _, name := range []string{"kraken", "bitfinex", "coinranking"} {
		t.Run(name, func(t *testing.T) {
			instrument := "XLTCZUSD"
			body := fmt.Sprintf(`{"error":[],"result":{"XLTCZUSD":[["123.456","1",%d]]}}`, stamp)
			if name == "bitfinex" {
				instrument = "tLTCUSD"
				body = fmt.Sprintf(`[[1,%d,1,123.456]]`, stamp*1000)
			} else if name == "coinranking" {
				instrument = "ltc-registry-id"
				body = `{"status":"success","data":{"coins":[{"uuid":"ltc-registry-id","symbol":"LTC","price":"123.456"}]}}`
			}
			requests := 0
			client := &http.Client{Transport: providerRoundTripFunc(func(request *http.Request) (*http.Response, error) {
				requests++
				if name == "coinranking" && len(request.URL.Query()["uuids[]"]) != 1 {
					t.Fatal("invalid mappings entered the batch")
				}
				return providerResponse(body), nil
			})}
			var provider Provider = NewKrakenProvider(client)
			if name == "bitfinex" {
				provider = NewBitfinexProvider(client)
			} else if name == "coinranking" {
				provider = NewCoinrankingProvider(client, "key")
			}
			fixtures := providerTestAssets(name)
			duplicateCode := fixtures[0]
			duplicateCode.Instrument = fixtures[1].Instrument
			duplicateInstrument := fixtures[2]
			duplicateInstrument.CoinCode = "ambiguous-eth"
			assets := []Asset{
				{CoinCode: "ltc", Symbol: "LTC", Instrument: instrument},
				{CoinCode: "typo", Symbol: "TYPO", Instrument: "../bad-mapping"},
				fixtures[0], duplicateCode, fixtures[2], duplicateInstrument,
			}
			observations, err := provider.Fetch(context.Background(), assets)
			var providerErr *ProviderError
			if requests != 1 || len(observations) != 1 || observations[0].CoinCode != "ltc" ||
				!errors.As(err, &providerErr) || providerErr.Code != "invalid_mapping" {
				t.Fatalf("mapping errors blocked or contaminated LTC: requests=%d observations=%v err=%v", requests, observations, err)
			}
		})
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
}
