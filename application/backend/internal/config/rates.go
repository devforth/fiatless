package config

// Polling cadences are fixed to stay within the providers' free quotas; no provider takes a key.
type RatesConfig struct {
	Enabled bool `env:"ENABLED, default=false"`
}
