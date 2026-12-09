package config

import (
	"time"

	"github.com/devforth/fiatless/application/backend/internal/rates"
)

// Polling cadences are fixed to stay within the providers' free quotas; no provider takes a key.
type RatesConfig struct {
	Enabled         bool          `env:"ENABLED, default=false"`
	MaxAge          time.Duration `env:"MAX_AGE, default=5m"`
	MaxDeviationBPS int           `env:"MAX_DEVIATION_BPS, default=200"`
}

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
	return c.Policy().Validate()
}
