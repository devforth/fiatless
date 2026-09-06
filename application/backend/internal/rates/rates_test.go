package rates

import (
	"encoding/json"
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
