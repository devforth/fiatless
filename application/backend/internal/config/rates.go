package config

import (
	"fmt"
	"time"

	"fiatless/internal/rates"
)

// RatesConfig enables reference-data collection independently of wallet keys.
// Polling cadences are fixed to respect the providers' free quotas.
type RatesConfig struct {
	Enabled           bool          `env:"ENABLED, default=false"`
	CoinrankingAPIKey string        `env:"COINRANKING_API_KEY"`
	MaxAge            time.Duration `env:"MAX_AGE, default=2m"`
	MaxDeviationBPS   int           `env:"MAX_DEVIATION_BPS, default=200"`
}

func (RatesConfig) String() string   { return "RatesConfig{redacted}" }
func (RatesConfig) GoString() string { return "RatesConfig{redacted}" }

func (c RatesConfig) Policy() rates.Policy {
	p := rates.DefaultPolicy()
	if c.MaxAge != 0 {
		p.MaxAge = c.MaxAge
	}
	if c.MaxDeviationBPS != 0 {
		p.MaxDeviationBPS = c.MaxDeviationBPS
	}
	return p
}

func (c RatesConfig) Validate() error {
	if err := c.Policy().Validate(); err != nil {
		return err
	}
	if len(c.CoinrankingAPIKey) > 512 {
		return fmt.Errorf("RATES_COINRANKING_API_KEY is too long")
	}
	for _, char := range c.CoinrankingAPIKey {
		if char < 33 || char > 126 {
			return fmt.Errorf("RATES_COINRANKING_API_KEY must contain printable non-space ASCII only")
		}
	}
	return nil
}
