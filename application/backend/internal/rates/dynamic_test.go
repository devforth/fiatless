package rates

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

func TestAggregationDoesNotMaintainAnAssetAllowlist(t *testing.T) {
	now := time.Now().UTC()
	observations := []Observation{
		{CoinCode: "new-admin-coin", Provider: "kraken", Instrument: "NEWUSD", QuoteCurrency: "USD", Price: decimal.NewFromInt(100), ReceivedAt: now, SourceUpdatedAt: &now},
		{CoinCode: "new-admin-coin", Provider: "bitfinex", Instrument: "tNEWUSD", QuoteCurrency: "USD", Price: decimal.NewFromInt(101), ReceivedAt: now, SourceUpdatedAt: &now},
	}
	if got := Aggregate(uuid.New(), "new-admin-coin", observations, now, DefaultPolicy()); !got.UsableForQuote || got.Status != "fresh" {
		t.Fatalf("a dynamic coin was rejected by aggregation: %+v", got)
	}
	for _, code := range []string{"", "btc,eth", "btc eth", "btc\n", "btc\x00", strings.Repeat("a", 129), string([]byte{0xff})} {
		if ValidCoinCode(code) {
			t.Errorf("invalid coin code accepted: %q", code)
		}
	}
	for _, code := range []string{"ltc", "new-admin-coin", "Wrapped.BTC", "custom_token"} {
		if !ValidCoinCode(code) {
			t.Errorf("dynamic coin code rejected: %q", code)
		}
	}
}
