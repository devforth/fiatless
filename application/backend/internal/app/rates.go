package app

import (
	"context"
	"net/http"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	"github.com/devforth/fiatless/application/backend/internal/rates"
	"github.com/devforth/fiatless/application/backend/internal/tasks"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func buildRatesTasks(store *rates.Store, cfg config.RatesConfig, db *gorm.DB, networks []uuid.UUID) []tasks.Task {
	if !cfg.Enabled {
		return nil
	}
	return append(providerTasks(store, rates.DefaultPolicy(), []rates.Provider{
		rates.NewKrakenProvider(rateHTTPClient(rates.RequestsPerSecond("kraken"))),
		rates.NewBitfinexProvider(rateHTTPClient(rates.RequestsPerSecond("bitfinex"))),
		rates.NewBitstampProvider(rateHTTPClient(rates.RequestsPerSecond("bitstamp"))),
		rates.NewGeminiProvider(rateHTTPClient(rates.RequestsPerSecond("gemini"))),
		rates.NewBTSEProvider(rateHTTPClient(rates.RequestsPerSecond("btse"))),
	}), closesTask(store, rates.DefaultPolicy(), db, networks))
}

// A coin's day closes on the last fresh aggregate written before midnight UTC, at most this long before it.
const closeTick = time.Minute

// The fresh rates a pass finds close the day, and price a transaction that confirmed with none in the past day.
func closesTask(store *rates.Store, policy rates.Policy, db *gorm.DB, networks []uuid.UUID) tasks.Task {
	tick := closeTick
	return tasks.Task{
		Name: "market-rates-closes", Timeout: time.Minute, CycleDelay: &tick, Optional: true,
		Do: func(ctx context.Context) error {
			fresh, err := store.KeepDailyCloses(ctx, policy)
			if err != nil {
				return err
			}
			return confirmationworker.FillLateUSDRates(ctx, db, fresh, networks)
		},
	}
}

// What a confirmed transaction keeps as its USD rates: GET /rates' figures, none while rates are off.
func usdRateReader(store *rates.Store, cfg config.RatesConfig) confirmationworker.USDRateReader {
	if !cfg.Enabled {
		return nil
	}
	return func(ctx context.Context) ([]rates.Rate, error) { return store.List(ctx, nil, rates.DefaultPolicy()) }
}

// One task per provider, each asking every tick whether its provider is due: a slow or failing venue holds only itself.
func providerTasks(store *rates.Store, policy rates.Policy, providers []rates.Provider) []tasks.Task {
	tick := rates.PollTick
	built := make([]tasks.Task, 0, len(providers))
	for _, provider := range providers {
		built = append(built, tasks.Task{
			Name: "market-rates-" + provider.Name(), Timeout: time.Minute, CycleDelay: &tick, Optional: true,
			Do: func(ctx context.Context) error { return store.Collect(ctx, []rates.Provider{provider}, policy) },
		})
	}
	return built
}

func rateHTTPClient(rps float64) *http.Client {
	return &http.Client{
		Timeout: 8 * time.Second,
		Transport: httpclient.NewRateLimitedTransport(rps,
			httpclient.NewRestrictedTransport(false)),
		CheckRedirect: httpclient.RefuseRedirect,
	}
}
