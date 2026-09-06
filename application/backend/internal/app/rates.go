package app

import (
	"context"
	"net/http"
	"time"

	"fiatless/internal/config"
	"fiatless/internal/rates"
	"fiatless/internal/tasks"
	"fiatless/pkg/httpclient"
)

func buildRatesTask(store *rates.Store, cfg config.RatesConfig) *tasks.Task {
	if !cfg.Enabled {
		return nil
	}
	// Keyless venues, so all four run unconditionally. Bitstamp and Gemini are
	// paced at one request per second, well inside both published limits.
	providers := []rates.Provider{
		rates.NewKrakenProvider(rateHTTPClient(1)),
		rates.NewBitfinexProvider(rateHTTPClient(0.2)),
		rates.NewBitstampProvider(rateHTTPClient(1)),
		rates.NewGeminiProvider(rateHTTPClient(1)),
	}
	if cfg.CoinrankingAPIKey != "" {
		providers = append(providers, rates.NewCoinrankingProvider(rateHTTPClient(1), cfg.CoinrankingAPIKey))
	}
	cycle := time.Minute
	return &tasks.Task{
		Name: "market-rates", Timeout: 55 * time.Second, CycleDelay: &cycle,
		Optional: true,
		Do:       func(ctx context.Context) error { return store.Collect(ctx, providers, cfg.Policy()) },
	}
}

func rateHTTPClient(rps float64) *http.Client {
	return &http.Client{
		Timeout: 8 * time.Second,
		Transport: httpclient.NewRateLimitedTransport(rps,
			httpclient.NewRestrictedTransport(false)),
		CheckRedirect: httpclient.RefuseRedirect,
	}
}
