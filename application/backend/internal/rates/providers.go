package rates

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Provider clients supply request timeouts and rate limiting. Fetch performs
// sequential requests; a nonempty Coinranking Fetch costs one API call.
type httpRateProvider struct {
	name   string
	client *http.Client
	key    string
}

func NewKrakenProvider(client *http.Client) Provider {
	return &httpRateProvider{name: "kraken", client: client}
}

func NewBitfinexProvider(client *http.Client) Provider {
	return &httpRateProvider{name: "bitfinex", client: client}
}

func NewBitstampProvider(client *http.Client) Provider {
	return &httpRateProvider{name: "bitstamp", client: client}
}

func NewGeminiProvider(client *http.Client) Provider {
	return &httpRateProvider{name: "gemini", client: client}
}

func NewCoinrankingProvider(client *http.Client, key string) Provider {
	return &httpRateProvider{name: "coinranking", client: client, key: key}
}

func (p *httpRateProvider) Name() string { return p.name }

var krakenUSDInstrument = regexp.MustCompile(`^[A-Z0-9]{2,24}USD$`)
var bitfinexUSDInstrument = regexp.MustCompile(`^t[A-Z0-9]{2,24}:?USD$`)

// Bitstamp and Gemini both name a market by its lowercase pair (btcusd), so
// they share one pattern. The case difference alone keeps a Kraken or Bitfinex
// mapping from being accepted under a Bitstamp or Gemini identity.
var lowercaseUSDInstrument = regexp.MustCompile(`^[a-z0-9]{2,24}usd$`)
var coinrankingInstrument = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ValidInstrument reports whether instrument has the shape provider's adapter
// fetches. POST /api/v1/coins asks this before storing a rate_sources mapping,
// so one the collector would silently drop is refused at the door instead.
func ValidInstrument(provider, instrument string) bool {
	switch provider {
	case "kraken":
		return krakenUSDInstrument.MatchString(instrument)
	case "bitfinex":
		return bitfinexUSDInstrument.MatchString(instrument)
	case "bitstamp", "gemini":
		return lowercaseUSDInstrument.MatchString(instrument)
	case "coinranking":
		return coinrankingInstrument.MatchString(instrument)
	}
	return false
}

// errNoRecentTrade marks a dormant market: the venue answered correctly and had
// no trade to report. That is an absence of evidence, not a provider failure.
var errNoRecentTrade = errors.New("no recent trade")

func (p *httpRateProvider) Fetch(ctx context.Context, assets []Asset) ([]Observation, error) {
	if len(assets) == 0 {
		return nil, nil
	}
	if ctx.Err() != nil || p.client == nil || (p.name == "coinranking" && strings.TrimSpace(p.key) == "") {
		return nil, &ProviderError{Code: "unavailable"}
	}
	assets, mappingErr := p.filterAssets(assets)
	if len(assets) == 0 {
		return nil, mappingErr
	}
	if p.name == "coinranking" {
		observations, err := p.fetchCoinranking(ctx, assets)
		if err == nil {
			err = mappingErr
		}
		return observations, err
	}
	var observations []Observation
	fetchErr := mappingErr
	for _, asset := range assets {
		if ctx.Err() != nil {
			return observations, &ProviderError{Code: "unavailable"}
		}
		observation, err := p.fetchTrade(ctx, asset)
		if errors.Is(err, errNoRecentTrade) {
			continue
		}
		if err != nil {
			fetchErr = err
			// Stop immediately on provider throttling instead of spending the
			// remaining pair requests against an unavailable endpoint.
			if providerErr, ok := err.(*ProviderError); ok &&
				(providerErr.Code == "rate_limited" || providerErr.RetryAfter > 0) {
				return observations, err
			}
			continue
		}
		observations = append(observations, observation)
	}
	return observations, fetchErr
}

// fetchTrade routes one pair request to the venue that owns the mapping. An
// unrecognised name fails closed: fetching it from whichever endpoint happens
// to sit in an else branch would file another exchange's price under its name.
func (p *httpRateProvider) fetchTrade(ctx context.Context, asset Asset) (Observation, error) {
	switch p.name {
	case "kraken":
		return p.fetchKrakenTrade(ctx, asset)
	case "bitfinex":
		return p.fetchBitfinexTrade(ctx, asset)
	case "bitstamp":
		return p.fetchBitstampTrade(ctx, asset)
	case "gemini":
		return p.fetchGeminiTrade(ctx, asset)
	}
	return Observation{}, &ProviderError{Code: "unavailable"}
}

func (p *httpRateProvider) filterAssets(assets []Asset) ([]Asset, error) {
	limit := providerBatchLimit(p.name)
	if limit == 0 || len(assets) > limit {
		return nil, &ProviderError{Code: "invalid_mapping"}
	}
	codes, instruments := make(map[string]int), make(map[string]int)
	for _, asset := range assets {
		codes[asset.CoinCode]++
		instruments[asset.Instrument]++
	}
	var valid []Asset
	var mappingErr error
	for _, asset := range assets {
		if !ValidCoinCode(asset.CoinCode) ||
			asset.Symbol == "" || len(asset.Symbol) > 100 || strings.TrimSpace(asset.Symbol) != asset.Symbol ||
			!ValidInstrument(p.name, asset.Instrument) || codes[asset.CoinCode] > 1 || instruments[asset.Instrument] > 1 {
			mappingErr = &ProviderError{Code: "invalid_mapping"}
			continue
		}
		valid = append(valid, asset)
	}
	return valid, mappingErr
}

func (p *httpRateProvider) fetchKrakenTrade(ctx context.Context, asset Asset) (Observation, error) {
	var response struct {
		Error  []string                   `json:"error"`
		Result map[string]json.RawMessage `json:"result"`
	}
	received, err := p.getJSON(ctx, "https://api.kraken.com/0/public/Trades?count=1&pair="+url.QueryEscape(asset.Instrument), &response)
	if err != nil {
		return Observation{}, err
	}
	if len(response.Error) != 0 {
		for _, code := range response.Error {
			if strings.Contains(strings.ToLower(code), "rate limit") {
				return Observation{}, &ProviderError{Code: "rate_limited", RetryAfter: time.Minute}
			}
		}
		return Observation{}, &ProviderError{Code: "unavailable"}
	}
	var trades [][]json.RawMessage
	if json.Unmarshal(response.Result[asset.Instrument], &trades) != nil || len(trades) != 1 || len(trades[0]) < 3 {
		return Observation{}, &ProviderError{Code: "invalid_response"}
	}
	updated, err := tradeTimestamp(trades[0][2], false)
	if err != nil {
		return Observation{}, err
	}
	return p.observation(asset.CoinCode, asset.Instrument, trades[0][0], &updated, received)
}

func (p *httpRateProvider) fetchBitfinexTrade(ctx context.Context, asset Asset) (Observation, error) {
	var trades [][]json.RawMessage
	received, err := p.getJSON(ctx, "https://api-pub.bitfinex.com/v2/trades/"+url.PathEscape(asset.Instrument)+"/hist?limit=1&sort=-1", &trades)
	if err != nil {
		return Observation{}, err
	}
	if len(trades) != 1 || len(trades[0]) < 4 {
		return Observation{}, &ProviderError{Code: "invalid_response"}
	}
	updated, err := tradeTimestamp(trades[0][1], true)
	if err != nil {
		return Observation{}, err
	}
	return p.observation(asset.CoinCode, asset.Instrument, trades[0][3], &updated, received)
}

// fetchBitstampTrade asks for the last hour only, so a dormant market answers
// with an empty array instead of handing back a price hours out of date.
func (p *httpRateProvider) fetchBitstampTrade(ctx context.Context, asset Asset) (Observation, error) {
	var trades []struct {
		Date  json.RawMessage `json:"date"`
		Price json.RawMessage `json:"price"`
	}
	received, err := p.getJSON(ctx, "https://www.bitstamp.net/api/v2/transactions/"+url.PathEscape(asset.Instrument)+"/?time=hour", &trades)
	if err != nil {
		return Observation{}, err
	}
	if len(trades) == 0 {
		return Observation{}, errNoRecentTrade
	}
	updated, err := tradeTimestamp(unquoteJSONString(trades[0].Date), false)
	if err != nil {
		return Observation{}, err
	}
	return p.observation(asset.CoinCode, asset.Instrument, trades[0].Price, &updated, received)
}

// fetchGeminiTrade takes the newest trade whatever its age: Gemini has no
// time window on this endpoint. An old trade is recorded with its real source
// time, which the freshness policy then rejects on its own merits.
func (p *httpRateProvider) fetchGeminiTrade(ctx context.Context, asset Asset) (Observation, error) {
	var trades []struct {
		TimestampMS json.RawMessage `json:"timestampms"`
		Price       json.RawMessage `json:"price"`
	}
	received, err := p.getJSON(ctx, "https://api.gemini.com/v1/trades/"+url.PathEscape(asset.Instrument)+"?limit_trades=1", &trades)
	if err != nil {
		return Observation{}, err
	}
	if len(trades) == 0 {
		return Observation{}, errNoRecentTrade
	}
	updated, err := tradeTimestamp(trades[0].TimestampMS, true)
	if err != nil {
		return Observation{}, err
	}
	return p.observation(asset.CoinCode, asset.Instrument, trades[0].Price, &updated, received)
}

// unquoteJSONString unwraps Bitstamp's quoted unix seconds at its own call
// site. tradeTimestamp therefore stays strict about the bare JSON numbers
// Kraken and Bitfinex send, and Bitstamp stays strict about its quoted form:
// anything that is not a JSON string yields nil, which tradeTimestamp rejects.
func unquoteJSONString(raw json.RawMessage) json.RawMessage {
	var text string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &text) != nil {
		return nil
	}
	return json.RawMessage(text)
}

func (p *httpRateProvider) fetchCoinranking(ctx context.Context, assets []Asset) ([]Observation, error) {
	query := url.Values{"referenceCurrencyUuid": {"yhjMzLPhuIDl"}, "limit": {strconv.Itoa(len(assets))}}
	byID := make(map[string]Asset, len(assets))
	for _, asset := range assets {
		query.Add("uuids[]", asset.Instrument)
		byID[asset.Instrument] = asset
	}
	var response struct {
		Status string `json:"status"`
		Data   struct {
			Coins []struct {
				UUID   string          `json:"uuid"`
				Symbol string          `json:"symbol"`
				Price  json.RawMessage `json:"price"`
			} `json:"coins"`
		} `json:"data"`
	}
	received, err := p.getJSON(ctx, "https://api.coinranking.com/v2/coins?"+query.Encode(), &response)
	if err != nil {
		return nil, err
	}
	if response.Status != "success" {
		return nil, &ProviderError{Code: "invalid_response"}
	}
	var observations []Observation
	var fetchErr error
	seen := make(map[string]bool, len(assets))
	for _, coin := range response.Data.Coins {
		asset, ok := byID[coin.UUID]
		if !ok || seen[coin.UUID] || coin.Symbol != asset.Symbol {
			return nil, &ProviderError{Code: "invalid_response"}
		}
		seen[coin.UUID] = true
		// The batch schema has no price timestamp. listedAt is the date of
		// listing, not the observation time; retain unknown freshness as nil.
		observation, err := p.observation(asset.CoinCode, coin.UUID, coin.Price, nil, received)
		if err != nil {
			fetchErr = err
			continue
		}
		observations = append(observations, observation)
	}
	if len(observations) != len(assets) && fetchErr == nil {
		fetchErr = &ProviderError{Code: "invalid_response"}
	}
	return observations, fetchErr
}

func (p *httpRateProvider) observation(code, instrument string, raw json.RawMessage, updated *time.Time, received time.Time) (Observation, error) {
	priceText := string(raw)
	if len(raw) > 0 && raw[0] == '"' {
		if json.Unmarshal(raw, &priceText) != nil {
			return Observation{}, &ProviderError{Code: "invalid_response"}
		}
	}
	price, err := ParsePrice(priceText)
	if err != nil {
		return Observation{}, &ProviderError{Code: "invalid_response"}
	}
	observation := Observation{CoinCode: code, Provider: p.name, Instrument: instrument,
		QuoteCurrency: "USD", Price: price, SourceUpdatedAt: updated, ReceivedAt: received}
	if ValidateObservation(observation, received) != nil {
		return Observation{}, &ProviderError{Code: "invalid_response"}
	}
	return observation, nil
}

func (p *httpRateProvider) getJSON(ctx context.Context, endpoint string, target any) (time.Time, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return time.Time{}, &ProviderError{Code: "unavailable"}
	}
	request.Header.Set("Accept", "application/json")
	if p.name == "coinranking" {
		request.Header.Set("x-access-token", p.key)
	}
	response, err := p.client.Do(request)
	if err != nil {
		return time.Time{}, &ProviderError{Code: "unavailable"}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		code := "http_error"
		if response.StatusCode == http.StatusTooManyRequests {
			code = "rate_limited"
		}
		return time.Time{}, &ProviderError{Code: code, RetryAfter: providerRetryAfter(response.Header.Get("Retry-After"), time.Now())}
	}
	const maxResponseBytes = 1 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	received := time.Now().UTC()
	if err != nil {
		return time.Time{}, &ProviderError{Code: "unavailable"}
	}
	if len(body) > maxResponseBytes || json.Unmarshal(body, target) != nil {
		return time.Time{}, &ProviderError{Code: "invalid_response"}
	}
	return received, nil
}

func tradeTimestamp(raw json.RawMessage, milliseconds bool) (time.Time, error) {
	invalid := &ProviderError{Code: "invalid_response"}
	text := string(raw)
	secondsText, fraction, hasFraction := strings.Cut(text, ".")
	seconds, err := strconv.ParseInt(secondsText, 10, 64)
	if err != nil || seconds <= 0 {
		return time.Time{}, invalid
	}
	if milliseconds {
		if hasFraction || seconds > 4102444800000 {
			return time.Time{}, invalid
		}
		return time.UnixMilli(seconds).UTC(), nil
	}
	if seconds > 4102444800 || len(fraction) > 9 || (hasFraction && fraction == "") {
		return time.Time{}, invalid
	}
	for _, digit := range fraction {
		if digit < '0' || digit > '9' {
			return time.Time{}, invalid
		}
	}
	nanos, err := strconv.ParseInt(fraction+strings.Repeat("0", 9-len(fraction)), 10, 64)
	if err != nil {
		return time.Time{}, invalid
	}
	return time.Unix(seconds, nanos).UTC(), nil
}

func providerRetryAfter(value string, now time.Time) time.Duration {
	const maximum = 24 * time.Hour
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds <= 0 {
			return 0
		}
		if seconds > int64(maximum/time.Second) {
			return maximum
		}
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil && date.After(now) {
		return min(date.Sub(now), maximum)
	}
	return 0
}
