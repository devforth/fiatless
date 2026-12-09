package config

import (
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/rates"
)

func TestRatesConfigurationIsBoundedByThePolling(t *testing.T) {
	if (RatesConfig{}).Policy() != rates.DefaultPolicy() {
		t.Fatal("zero config does not use safe defaults")
	}
	// Below three polls of the slowest provider a healthy price would go stale between its polls.
	for _, cfg := range []RatesConfig{
		{MaxAge: -time.Second}, {MaxAge: 30 * time.Second}, {MaxAge: rates.MinimumMaxAge() - time.Second},
		{MaxAge: 10 * time.Minute}, {MaxDeviationBPS: -1}, {MaxDeviationBPS: 1001},
	} {
		if cfg.Validate() == nil {
			t.Fatalf("unsafe config accepted: %+v", cfg)
		}
	}
	for _, cfg := range []RatesConfig{{Enabled: true}, {MaxAge: rates.MinimumMaxAge()}, {MaxAge: 5 * time.Minute}} {
		if err := cfg.Validate(); err != nil {
			t.Fatalf("%+v refused: %v", cfg, err)
		}
	}
}
