package config

import "github.com/devforth/fiatless/application/backend/internal/rates"

// Polling cadences are fixed to stay within the providers' free quotas; no provider takes a key.
type RatesConfig struct {
	Enabled bool `env:"ENABLED, default=false"`
}

func (RatesConfig) Policy() rates.Policy { return rates.DefaultPolicy() }
