package config

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"fiatless/internal/rates"
)

func TestRatesConfigurationBoundsAndRedactsCredentials(t *testing.T) {
	if (RatesConfig{}).Policy() != rates.DefaultPolicy() {
		t.Fatal("zero config does not use safe defaults")
	}
	for _, cfg := range []RatesConfig{
		{MaxAge: -time.Second}, {MaxAge: 10 * time.Minute}, {MaxDeviationBPS: -1}, {MaxDeviationBPS: 1001},
		{CoinrankingAPIKey: "key\r\nInjected: true"}, {CoinrankingAPIKey: strings.Repeat("x", 513)},
	} {
		if cfg.Validate() == nil {
			t.Fatalf("unsafe config accepted: %v", cfg)
		}
	}
	cfg := RatesConfig{Enabled: true, CoinrankingAPIKey: "secret-do-not-log"}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprintf("%v %+v %#v", cfg, cfg, cfg), cfg.CoinrankingAPIKey) {
		t.Fatal("key leaked through formatting")
	}
}
