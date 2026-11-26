package rates

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"fiatless/internal/constants"

	"github.com/shopspring/decimal"
)

func TestAggregateRequiresFreshIndependentAgreement(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	observation := func(provider, price string, age time.Duration) Observation {
		stamp := now.Add(-age)
		return Observation{CoinCode: "btc", Provider: provider, Instrument: "BTC/USD",
			QuoteCurrency: "USD", Price: decimal.RequireFromString(price),
			SourceUpdatedAt: &stamp, ReceivedAt: now}
	}
	unknownTime := observation("btse", "101", 0)
	unknownTime.SourceUpdatedAt = nil
	wrongQuote := observation("bitfinex", "101", 0)
	wrongQuote.QuoteCurrency = "USDT"
	for _, tc := range []struct {
		name   string
		input  []Observation
		status string
		price  string
		count  int
	}{
		{"two agree", []Observation{observation("kraken", "100", time.Second), observation("bitfinex", "101", time.Second)}, "fresh", "100.5", 2},
		{"median of three", []Observation{observation("kraken", "100", time.Second), observation("bitfinex", "101", time.Second), observation("btse", "102", time.Second)}, "fresh", "101", 3},
		{"outlier excluded", []Observation{observation("kraken", "100", time.Second), observation("bitfinex", "101", time.Second), observation("btse", "1000", time.Second)}, "fresh", "100.5", 2},
		{"disagreement", []Observation{observation("kraken", "100", time.Second), observation("bitfinex", "120", time.Second)}, "disputed", "", 0},
		{"no agreeing majority", []Observation{observation("kraken", "100", time.Second), observation("bitfinex", "102", time.Second), observation("btse", "104", time.Second)}, "disputed", "", 0},
		{"single source", []Observation{observation("kraken", "100", time.Second)}, "degraded", "100", 1},
		{"one provider cannot vote twice", []Observation{observation("kraken", "100", time.Second), observation("kraken", "100", time.Second)}, "degraded", "100", 1},
		{"receipt does not renew old trade", []Observation{observation("kraken", "100", 6*time.Minute), observation("bitfinex", "101", time.Second)}, "degraded", "101", 1},
		{"expiry is exclusive", []Observation{observation("kraken", "100", 5*time.Minute)}, "stale", "", 0},
		{"unknown trade time never votes", []Observation{observation("kraken", "100", time.Second), unknownTime}, "degraded", "100", 1},
		{"unknown time display only", []Observation{unknownTime}, "degraded", "101", 1},
		{"future source excluded", []Observation{observation("kraken", "100", -time.Minute), observation("bitfinex", "101", time.Second)}, "degraded", "101", 1},
		{"USDT is not USD", []Observation{observation("kraken", "100", time.Second), wrongQuote}, "degraded", "100", 1},
		{"no data", nil, "unavailable", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := Aggregate("btc", tc.input, now, DefaultPolicy())
			if result.Status != tc.status || len(result.Sources) != tc.count {
				t.Fatalf("aggregate = %+v", result)
			}
			if tc.price == "" {
				if result.Price != nil {
					t.Fatalf("unavailable price = %s", result.Price)
				}
			} else if result.Price == nil || result.Price.String() != tc.price {
				t.Fatalf("price = %v, want %s", result.Price, tc.price)
			}
		})
	}
}

func TestAggregatePreservesPricePrecisionAndExpiry(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	first, second := now.Add(-time.Minute), now.Add(-30*time.Second)
	input := []Observation{
		{CoinCode: "trx", Provider: "kraken", Instrument: "TRXUSD", QuoteCurrency: "USD", Price: decimal.RequireFromString("0.123456789012345678901234"), SourceUpdatedAt: &first, ReceivedAt: now},
		{CoinCode: "trx", Provider: "bitfinex", Instrument: "tTRXUSD", QuoteCurrency: "USD", Price: decimal.RequireFromString("0.123456789012345678901236"), SourceUpdatedAt: &second, ReceivedAt: now},
	}
	result := Aggregate("trx", input, now, DefaultPolicy())
	if result.Price == nil || result.Price.String() != "0.123456789012345678901235" ||
		result.AsOf == nil || !result.AsOf.Equal(first) || result.ExpiresAt == nil || !result.ExpiresAt.Equal(now.Add(4*time.Minute)) {
		t.Fatalf("precision/times = %+v", result)
	}
	body, err := json.Marshal(result)
	if err != nil || !strings.Contains(string(body), `"price_usd":"0.123456789012345678901235"`) {
		t.Fatalf("price is not an exact JSON string: %s, %v", body, err)
	}
	expired := Aggregate("trx", input, now.Add(5*time.Minute), DefaultPolicy())
	if expired.Status != "stale" || expired.Price != nil {
		t.Fatalf("stopped collector left a fresh price: %+v", expired)
	}
}

func TestParsePriceRejectsUnsafeNumbers(t *testing.T) {
	for _, raw := range []string{"", "0", "-1", "NaN", "Infinity", "1e2147483647", "1e-2147483648", "1e19", "1e-25", " 1", "+1", "1.2.3", strings.Repeat("1", 129)} {
		if _, err := ParsePrice(raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	for _, raw := range []string{"0.000000000000000000000001", "1e-18", "123456.7890123456789", "1e18"} {
		if _, err := ParsePrice(raw); err != nil {
			t.Errorf("refused %q: %v", raw, err)
		}
	}
}

// Keep every price in a case distinct: coinciding right and wrong answers pass broken code.
func rateAt(now time.Time, provider, price string) Observation {
	stamp := now.Add(-time.Second)
	return Observation{CoinCode: "btc", Provider: provider, Instrument: "XXBTZUSD",
		QuoteCurrency: "USD", Price: decimal.RequireFromString(price),
		SourceUpdatedAt: &stamp, ReceivedAt: now}
}

func TestThreeOriginsDisagreeAndOnlyTheWrongOneIsDisabled(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	healthy := []Observation{
		rateAt(now, "kraken", "2.90"), rateAt(now, "bitfinex", "2.93"), rateAt(now, "bitstamp", "2.88"),
	}
	if disabled := EvaluateSourceStates(healthy, now, DefaultPolicy()); len(disabled) != 0 {
		t.Fatalf("a healthy spread disabled %+v", disabled)
	}
	next := []Observation{
		rateAt(now, "kraken", "2.92"), rateAt(now, "bitfinex", "4.95"), rateAt(now, "bitstamp", "2.91"),
	}
	disabled := EvaluateSourceStates(next, now, DefaultPolicy())
	if len(disabled) != 1 {
		t.Fatalf("disabled = %+v, want exactly bitfinex", disabled)
	}
	got := disabled[0]
	if got.CoinCode != "btc" || got.Provider != "bitfinex" || got.Enabled ||
		got.Reason != ReasonOutlier || got.ChangedBy != "collector" {
		t.Fatalf("suspension identity = %+v", got)
	}
	if got.ObservedPrice == nil || got.ObservedPrice.String() != "4.95" ||
		got.PeerMedian == nil || got.PeerMedian.String() != "2.92" ||
		got.DeviationBPS == nil || *got.DeviationBPS != 6952 || got.PeerCount == nil || *got.PeerCount != 3 {
		t.Fatalf("evidence = %+v", got)
	}
}

func TestAMarketWideMoveDisablesNobody(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	moved := []Observation{
		rateAt(now, "kraken", "5.80"), rateAt(now, "bitfinex", "5.86"), rateAt(now, "bitstamp", "5.76"),
	}
	if disabled := EvaluateSourceStates(moved, now, DefaultPolicy()); len(disabled) != 0 {
		t.Fatalf("a market-wide move disabled %+v", disabled)
	}
	rate := Aggregate("btc", moved, now, DefaultPolicy())
	if rate.Status != "fresh" || rate.Price == nil || rate.Price.String() != "5.8" {
		t.Fatalf("the moved market is not priced: %+v", rate)
	}
}

func TestTwoDisagreeingSourcesDisableNobodyAndStayDisputed(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	pair := []Observation{rateAt(now, "kraken", "2.90"), rateAt(now, "bitfinex", "4.95")}
	if disabled := EvaluateSourceStates(pair, now, DefaultPolicy()); len(disabled) != 0 {
		t.Fatalf("two sources convicted %+v", disabled)
	}
	rate := Aggregate("btc", pair, now, DefaultPolicy())
	if rate.Status != "disputed" || rate.Price != nil {
		t.Fatalf("two disagreeing sources = %+v", rate)
	}
}

func TestFourFreshSourcesExcludeTheOutlierInsteadOfDisputing(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	four := []Observation{
		rateAt(now, "kraken", "100"), rateAt(now, "bitfinex", "101"),
		rateAt(now, "bitstamp", "102"), rateAt(now, "gemini", "1000"),
	}
	rate := Aggregate("btc", four, now, DefaultPolicy())
	if rate.Status != "fresh" || rate.Price == nil || rate.Price.String() != "101" ||
		len(rate.Sources) != 3 || len(rate.Observations) != 4 {
		t.Fatalf("one outlier of four = %+v", rate)
	}
	if slices.Contains(rate.Sources, "gemini") {
		t.Fatalf("the outlier contributed: %v", rate.Sources)
	}
	disabled := EvaluateSourceStates(four, now, DefaultPolicy())
	if len(disabled) != 1 || disabled[0].Provider != "gemini" {
		t.Fatalf("disabled = %+v, want exactly gemini", disabled)
	}
}

func TestASuspendedSourceIsShownButNeverCounted(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)

	// A price peers would accept, so only the suspension keeps it out (2.915 from two, not 2.92 from three).
	plausible := rateAt(now, "bitfinex", "2.93")
	plausible.Disabled = true
	agreeing := []Observation{rateAt(now, "kraken", "2.92"), plausible, rateAt(now, "bitstamp", "2.91")}
	rate := Aggregate("btc", agreeing, now, DefaultPolicy())
	if rate.Status != "fresh" || rate.Price == nil || rate.Price.String() != "2.915" ||
		len(rate.Sources) != 2 || slices.Contains(rate.Sources, "bitfinex") {
		t.Fatalf("a suspended source still voted: %+v", rate)
	}
	if len(rate.Observations) != 3 {
		t.Fatalf("a suspended source vanished from the evidence: %+v", rate.Observations)
	}
	alone := Aggregate("btc", []Observation{rateAt(now, "kraken", "2.92"), plausible}, now, DefaultPolicy())
	if alone.Status != "degraded" || alone.Price == nil || alone.Price.String() != "2.92" {
		t.Fatalf("a suspended source propped up a quorum: %+v", alone)
	}

	outlying := rateAt(now, "bitfinex", "4.95")
	outlying.Disabled = true
	input := []Observation{rateAt(now, "kraken", "2.92"), outlying, rateAt(now, "bitstamp", "2.91")}
	if disabled := EvaluateSourceStates(input, now, DefaultPolicy()); len(disabled) != 0 {
		t.Fatalf("a suspended source was re-evaluated: %+v", disabled)
	}
}

func TestOnlyFreshTimestampedPeersCanAccuse(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	untimed := rateAt(now, "btse", "2.91")
	untimed.SourceUpdatedAt = nil
	aged := rateAt(now, "bitstamp", "2.90")
	old := now.Add(-6 * time.Minute)
	aged.SourceUpdatedAt = &old
	input := []Observation{rateAt(now, "kraken", "2.92"), rateAt(now, "bitfinex", "4.95"), untimed, aged}
	if disabled := EvaluateSourceStates(input, now, DefaultPolicy()); len(disabled) != 0 {
		t.Fatalf("untimed and stale prices formed a quorum: %+v", disabled)
	}
}

// Measured on nile2 at 2026-11-26 01:18:30Z: USDC's four venues, by trade and receipt age. Under the old 2-minute
// MaxAge, one poll cycle later only Kraken was fresh, so USDC went degraded and its 9,990 dropped out of the totals.
func TestAPriceStaysFreshUntilItsSlowestProviderPollsAgain(t *testing.T) {
	now := time.Date(2026, 11, 26, 1, 18, 30, 0, time.UTC)
	seen := func(provider, instrument, price string, traded, received time.Duration) Observation {
		trade := now.Add(-traded)
		return Observation{CoinCode: "usdc", Provider: provider, Instrument: instrument, QuoteCurrency: "USD",
			Price: decimal.RequireFromString(price), SourceUpdatedAt: &trade, ReceivedAt: now.Add(-received)}
	}
	measured := []Observation{
		seen("kraken", "USDCUSD", "0.9998", 15*time.Second, 12*time.Second),
		seen("gemini", "usdcusd", "0.99978", 85*time.Second, 72*time.Second),
		seen("bitfinex", "tUDCUSD", "1.0013", 139*time.Second, 117*time.Second),
		seen("bitstamp", "usdcusd", "0.99982", 532*time.Second, 492*time.Second),
	}
	// The worst moment: a whole slowest cycle on, before any provider has polled again.
	later := now.Add(SlowestPollCycle())
	if rate := Aggregate("usdc", measured, later, DefaultPolicy()); rate.Status != "fresh" || len(rate.Sources) != 3 {
		t.Fatalf("a poll cycle on, USDC is %s from %v: a priced coin fell out of the totals", rate.Status, rate.Sources)
	}
}

// RATES-ALL-STALE: every provider refreshed about every 2 minutes against a 2-minute MaxAge.
func TestTheAgeLimitLeavesThreePollsOfTheSlowestProvider(t *testing.T) {
	// Bitfinex: seven coins at one request per five seconds is 35 s, plus the tick its task waits.
	if cycle := SlowestPollCycle(); cycle != 40*time.Second {
		t.Fatalf("slowest poll cycle = %s, want Bitfinex's 40s", cycle)
	}
	for _, provider := range supportedProviders {
		if interval, err := providerInterval(provider); err != nil || interval > 30*time.Second || PollTick >= interval {
			t.Fatalf("%s is due every %s (%v), ticked every %s: want at most 30s and a faster tick", provider, interval,
				err, PollTick)
		}
	}
	if MinimumMaxAge() != 3*SlowestPollCycle() || DefaultPolicy().MaxAge != 5*time.Minute {
		t.Fatalf("minimum %s, default %s", MinimumMaxAge(), DefaultPolicy().MaxAge)
	}
	for age, valid := range map[time.Duration]bool{
		MinimumMaxAge() - time.Second: false, MinimumMaxAge(): true, 5 * time.Minute: true, 5*time.Minute + time.Second: false,
	} {
		if err := (Policy{MaxAge: age, MaxDeviationBPS: 200}).Validate(); (err == nil) != valid {
			t.Fatalf("MaxAge %s: %v, want valid=%v", age, err, valid)
		}
	}
}

// Hysteresis: suspended beyond the band, back only within half of it, judged only against a fresh rate of its peers.
func TestASuspendedSourceIsNearItsPeersOnlyWithinHalfTheBand(t *testing.T) {
	now := time.Date(2026, 11, 26, 2, 0, 0, 0, time.UTC)
	suspended := func(price string) Observation {
		o := rateAt(now, "bitfinex", price)
		o.Disabled = true
		return o
	}
	peers := []Observation{rateAt(now, "kraken", "100"), rateAt(now, "bitstamp", "100.4")}
	for price, near := range map[string]bool{"100.9": true, "99.3": true, "101.3": false, "99.1": false, "104.7": false} {
		judged := EvaluateRecoveries(append(slices.Clone(peers), suspended(price)), now, DefaultPolicy())
		if len(judged) != 1 || judged[0].Provider != "bitfinex" || judged[0].Near != near ||
			judged[0].PeerMedian.String() != "100.2" || judged[0].Price.String() != price {
			t.Fatalf("bitfinex at %s against peers at 100.2 = %+v, want near=%v", price, judged, near)
		}
	}
	// One enabled peer is no rate to come back to, an aged price is no evidence, and an enabled source is not judged.
	aged := suspended("100.1")
	old := now.Add(-6 * time.Minute)
	aged.SourceUpdatedAt = &old
	for name, input := range map[string][]Observation{
		"one peer":     {rateAt(now, "kraken", "100"), suspended("100.1")},
		"aged price":   append(slices.Clone(peers), aged),
		"none waiting": append(slices.Clone(peers), rateAt(now, "gemini", "100.3")),
	} {
		if judged := EvaluateRecoveries(input, now, DefaultPolicy()); len(judged) != 0 {
			t.Errorf("%s: judged %+v", name, judged)
		}
	}
}

// COINS-IS-ACTIVE: a coin is quoted exactly when it has rate sources; no rates read decides by the flag.
func TestNothingInRatesReadsIsActive(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(file, "_test.go") && strings.Contains(string(body), "is_active") {
			t.Errorf("%s reads is_active", file)
		}
	}
}

// COINRANKING-OUT: every list of providers is supportedProviders, and none names the retired one.
func TestEveryProviderListIsTheFiveKeylessVenues(t *testing.T) {
	if slices.Contains(supportedProviders, "coinranking") || len(supportedProviders) != 5 {
		t.Fatalf("supported providers %v", supportedProviders)
	}
	want := slices.Sorted(slices.Values(supportedProviders))
	read := func(path string) string {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	lists := map[string][]string{}
	for _, spec := range []string{"../../api/fiatless-v1.yaml", "../../api/fiatless-operator.yaml"} {
		found := regexp.MustCompile(`RateProvider:\s+type: string\s+enum: \[([^\]]*)\]`).FindStringSubmatch(read(spec))
		if found == nil {
			t.Fatalf("%s documents no RateProvider enum", spec)
		}
		lists[spec] = strings.Split(strings.ReplaceAll(found[1], " ", ""), ",")
	}
	console := read("../../../frontend/admin-app/custom/rateSources.ts")
	block := console[:strings.Index(console, "] as const;")]
	for _, match := range regexp.MustCompile(`name: "([a-z]+)"`).FindAllStringSubmatch(block, -1) {
		lists["custom/rateSources.ts"] = append(lists["custom/rateSources.ts"], match[1])
	}
	route := read("../routes/coins/routes.go")
	shapes := route[strings.Index(route, "instrumentShape = map[string]string{"):]
	for _, match := range regexp.MustCompile(`(?m)^\t\t"([a-z]+)":`).FindAllStringSubmatch(shapes[:strings.Index(shapes, "}")], -1) {
		lists["routes/coins instrumentShape"] = append(lists["routes/coins instrumentShape"], match[1])
	}
	for name, list := range lists {
		if got := slices.Sorted(slices.Values(list)); !slices.Equal(got, want) {
			t.Errorf("%s lists %v, want %v", name, got, want)
		}
	}
	if len(lists) != 4 {
		t.Fatalf("read %d provider lists, want 4: %v", len(lists), lists)
	}
	for _, coin := range constants.Coins {
		for provider := range coin.RateSources {
			if !SupportedProvider(provider) {
				t.Errorf("seed %s maps %s", coin.Code, provider)
			}
		}
	}
}
