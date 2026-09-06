package rates

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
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
	unknownTime := observation("coinranking", "101", 0)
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
		{"median of three", []Observation{observation("kraken", "100", time.Second), observation("bitfinex", "101", time.Second), observation("coinranking", "102", time.Second)}, "fresh", "101", 3},
		{"outlier excluded", []Observation{observation("kraken", "100", time.Second), observation("bitfinex", "101", time.Second), observation("coinranking", "1000", time.Second)}, "fresh", "100.5", 2},
		{"disagreement", []Observation{observation("kraken", "100", time.Second), observation("bitfinex", "120", time.Second)}, "disputed", "", 0},
		{"no agreeing majority", []Observation{observation("kraken", "100", time.Second), observation("bitfinex", "102", time.Second), observation("coinranking", "104", time.Second)}, "disputed", "", 0},
		{"single source", []Observation{observation("kraken", "100", time.Second)}, "degraded", "100", 1},
		{"one provider cannot vote twice", []Observation{observation("kraken", "100", time.Second), observation("kraken", "100", time.Second)}, "degraded", "100", 1},
		{"receipt does not renew old trade", []Observation{observation("kraken", "100", 3*time.Minute), observation("bitfinex", "101", time.Second)}, "degraded", "101", 1},
		{"expiry is exclusive", []Observation{observation("kraken", "100", 2*time.Minute)}, "stale", "", 0},
		{"unknown trade time never votes", []Observation{observation("kraken", "100", time.Second), unknownTime}, "degraded", "100", 1},
		{"unknown time display only", []Observation{unknownTime}, "degraded", "101", 1},
		{"future source excluded", []Observation{observation("kraken", "100", -time.Minute), observation("bitfinex", "101", time.Second)}, "degraded", "101", 1},
		{"USDT is not USD", []Observation{observation("kraken", "100", time.Second), wrongQuote}, "degraded", "100", 1},
		{"no data", nil, "unavailable", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := Aggregate(uuid.New(), "btc", tc.input, now, DefaultPolicy())
			if result.Status != tc.status || result.SourceCount != tc.count || result.UsableForQuote != (tc.status == "fresh") {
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
	id := uuid.New()
	result := Aggregate(id, "trx", input, now, DefaultPolicy())
	if result.Price == nil || result.Price.String() != "0.123456789012345678901235" ||
		result.AsOf == nil || !result.AsOf.Equal(first) || result.ExpiresAt == nil || !result.ExpiresAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("precision/times = %+v", result)
	}
	body, err := json.Marshal(result)
	if err != nil || !strings.Contains(string(body), `"price":"0.123456789012345678901235"`) {
		t.Fatalf("price is not an exact JSON string: %s, %v", body, err)
	}
	expired := Aggregate(id, "trx", input, now.Add(3*time.Minute), DefaultPolicy())
	if expired.Status != "stale" || expired.UsableForQuote || expired.Price != nil {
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

// rateAt builds a fresh, timestamped observation. Every price here is distinct
// from every other in its case: a fixture where the right and the wrong answer
// coincide passes against broken code.
func rateAt(now time.Time, provider, price string) Observation {
	stamp := now.Add(-time.Second)
	return Observation{CoinCode: "btc", Provider: provider, Instrument: "XXBTZUSD",
		QuoteCurrency: "USD", Price: decimal.RequireFromString(price),
		SourceUpdatedAt: &stamp, ReceivedAt: now}
}

// TestThreeOriginsDisagreeAndOnlyTheWrongOneIsDisabled is the owner's report,
// in their numbers: three origins at 2.90, 2.93 and 2.88 look fine; on the next
// fetch they read 2.92, 4.95 and 2.91, and origin B is wrong.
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
		got.DeviationBPS == nil || *got.DeviationBPS != 6952 {
		t.Fatalf("evidence = %+v", got)
	}
	if got.Detail != "price deviated 6952 bps from the 3-source median" {
		t.Fatalf("detail = %q", got.Detail)
	}
}

// TestAMarketWideMoveDisablesNobody is the reason this compares peers instead of
// each source's own previous price. Every source doubling is exactly what a real
// move looks like, and the sibling implementation this replaces would switch all
// three off at the moment the rate matters most.
func TestAMarketWideMoveDisablesNobody(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	moved := []Observation{
		rateAt(now, "kraken", "5.80"), rateAt(now, "bitfinex", "5.86"), rateAt(now, "bitstamp", "5.76"),
	}
	if disabled := EvaluateSourceStates(moved, now, DefaultPolicy()); len(disabled) != 0 {
		t.Fatalf("a market-wide move disabled %+v", disabled)
	}
	rate := Aggregate(uuid.New(), "btc", moved, now, DefaultPolicy())
	if rate.Status != "fresh" || rate.Price == nil || rate.Price.String() != "5.8" {
		t.Fatalf("the moved market is not priced: %+v", rate)
	}
}

// TestTwoDisagreeingSourcesDisableNobodyAndStayDisputed: with two prices there
// is no way to say which is wrong, so the rate reports the disagreement and the
// collector accuses nobody.
func TestTwoDisagreeingSourcesDisableNobodyAndStayDisputed(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	pair := []Observation{rateAt(now, "kraken", "2.90"), rateAt(now, "bitfinex", "4.95")}
	if disabled := EvaluateSourceStates(pair, now, DefaultPolicy()); len(disabled) != 0 {
		t.Fatalf("two sources convicted %+v", disabled)
	}
	rate := Aggregate(uuid.New(), "btc", pair, now, DefaultPolicy())
	if rate.Status != "disputed" || rate.Price != nil || rate.UsableForQuote {
		t.Fatalf("two disagreeing sources = %+v", rate)
	}
}

// TestFourFreshSourcesExcludeTheOutlierInsteadOfDisputing pins the generalised
// inlier filter. Bitstamp and Gemini made four fresh sources ordinary; at
// exactly four the filter used to be skipped and one outlier took the whole coin
// to `disputed`. The four prices differ, so "excluded" and "included" cannot
// produce the same number.
func TestFourFreshSourcesExcludeTheOutlierInsteadOfDisputing(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	four := []Observation{
		rateAt(now, "kraken", "100"), rateAt(now, "bitfinex", "101"),
		rateAt(now, "bitstamp", "102"), rateAt(now, "gemini", "1000"),
	}
	rate := Aggregate(uuid.New(), "btc", four, now, DefaultPolicy())
	if rate.Status != "fresh" || rate.Price == nil || rate.Price.String() != "101" ||
		rate.SourceCount != 3 || len(rate.Observations) != 4 {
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

// TestASuspendedSourceIsShownButNeverCounted covers the whole contract for a
// disabled pair in one place: no vote, no quorum, no price, no peer median —
// and still visible, because an operator deciding whether to restore it needs to
// see what it reports now.
func TestASuspendedSourceIsShownButNeverCounted(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)

	// The suspended source reports a price its peers would accept. The
	// read-time inlier filter therefore has no opinion about it, and only the
	// suspension can keep it out: counted, this rate is 2.92 from three
	// sources; excluded, it is 2.915 from two.
	plausible := rateAt(now, "bitfinex", "2.93")
	plausible.Disabled = true
	agreeing := []Observation{rateAt(now, "kraken", "2.92"), plausible, rateAt(now, "bitstamp", "2.91")}
	rate := Aggregate(uuid.New(), "btc", agreeing, now, DefaultPolicy())
	if rate.Status != "fresh" || rate.Price == nil || rate.Price.String() != "2.915" ||
		rate.SourceCount != 2 || slices.Contains(rate.Sources, "bitfinex") {
		t.Fatalf("a suspended source still voted: %+v", rate)
	}
	if len(rate.Observations) != 3 {
		t.Fatalf("a suspended source vanished from the evidence: %+v", rate.Observations)
	}
	// One enabled peer left, so the quorum goes with it rather than surviving on
	// a source nobody trusts.
	alone := Aggregate(uuid.New(), "btc", []Observation{rateAt(now, "kraken", "2.92"), plausible}, now, DefaultPolicy())
	if alone.Status != "degraded" || alone.Price == nil || alone.Price.String() != "2.92" || alone.UsableForQuote {
		t.Fatalf("a suspended source propped up a quorum: %+v", alone)
	}

	// And a suspended source is never re-judged, however wrong it now looks: it
	// stays off until a person clears it.
	outlying := rateAt(now, "bitfinex", "4.95")
	outlying.Disabled = true
	input := []Observation{rateAt(now, "kraken", "2.92"), outlying, rateAt(now, "bitstamp", "2.91")}
	if disabled := EvaluateSourceStates(input, now, DefaultPolicy()); len(disabled) != 0 {
		t.Fatalf("a suspended source was re-evaluated: %+v", disabled)
	}
}

// TestOnlyFreshTimestampedPeersCanAccuse: an untimed or aged price is not a peer,
// so it can neither be convicted nor be part of the majority that convicts.
func TestOnlyFreshTimestampedPeersCanAccuse(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	untimed := rateAt(now, "coinranking", "2.91")
	untimed.SourceUpdatedAt = nil
	aged := rateAt(now, "bitstamp", "2.90")
	old := now.Add(-3 * time.Minute)
	aged.SourceUpdatedAt = &old
	input := []Observation{rateAt(now, "kraken", "2.92"), rateAt(now, "bitfinex", "4.95"), untimed, aged}
	if disabled := EvaluateSourceStates(input, now, DefaultPolicy()); len(disabled) != 0 {
		t.Fatalf("untimed and stale prices formed a quorum: %+v", disabled)
	}
}
