package app

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	"github.com/devforth/fiatless/application/backend/internal/rates"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

func TestRatesTasksAreOptInOptionalAndOnePerProvider(t *testing.T) {
	if built := buildRatesTasks(nil, config.RatesConfig{}, nil, nil); built != nil {
		t.Fatalf("disabled rate collection scheduled %d tasks", len(built))
	}
	built := buildRatesTasks(nil, config.RatesConfig{Enabled: true}, nil, nil)
	names := map[string]bool{}
	for _, task := range built {
		// The tick under the interval: a provider due a moment after a tick waits one tick, not one interval.
		tick := rates.PollTick
		if task.Name == "market-rates-closes" {
			tick = closeTick
		}
		if !task.Optional || task.CycleDelay == nil || *task.CycleDelay != tick || task.Do == nil ||
			task.Timeout < time.Minute {
			t.Fatalf("unexpected rate task: %#v", task)
		}
		names[task.Name] = true
	}
	for _, provider := range []string{"kraken", "bitfinex", "bitstamp", "gemini", "btse", "closes"} {
		if !names["market-rates-"+provider] {
			t.Fatalf("no task runs %s on its own: %v", provider, names)
		}
	}
	if len(built) != len(names) || len(names) != 6 {
		t.Fatalf("tasks %v, want one per provider and the closes", names)
	}
	client := rateHTTPClient(1)
	if client.Timeout <= 0 || client.Transport == nil || client.CheckRedirect == nil {
		t.Fatal("rate HTTP client lacks outbound safeguards")
	}
	if err := client.CheckRedirect(&http.Request{}, nil); !errors.Is(err, httpclient.ErrRedirectRefused) {
		t.Fatalf("rate HTTP client's redirect check = %v, want it refused", err)
	}
}

type heldProvider struct {
	name, instrument, price string
	held                    chan struct{}
	entered                 chan struct{}
}

func (p *heldProvider) Name() string { return p.name }

func (p *heldProvider) Fetch(ctx context.Context, assets []rates.Asset) ([]rates.Observation, error) {
	if p.held != nil {
		close(p.entered)
		select {
		case <-p.held:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	now := time.Now().UTC()
	traded := now.Add(-time.Second)
	return []rates.Observation{{CoinCode: assets[0].CoinCode, Provider: p.name, Instrument: p.instrument,
		Price: decimal.RequireFromString(p.price), SourceUpdatedAt: &traded, ReceivedAt: now}}, nil
}

// One run polled every provider and waited for the slowest, so a hung venue held the rest's refresh.
func TestASlowProviderHoldsOnlyItsOwnTask(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol, rate_sources) VALUES (?, 'btc', 'Bitcoin', 'BTC',
		'{"kraken":"XXBTZUSD","bitfinex":"tBTCUSD"}')`, uuid.New())
	store, err := rates.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	slow := &heldProvider{name: "bitfinex", instrument: "tBTCUSD", price: "65010", held: make(chan struct{}),
		entered: make(chan struct{})}
	fast := &heldProvider{name: "kraken", instrument: "XXBTZUSD", price: "65000"}
	built := providerTasks(store, rates.DefaultPolicy(), []rates.Provider{slow, fast})
	task := func(name string) func(context.Context) error {
		for _, each := range built {
			if each.Name == "market-rates-"+name {
				return each.Do
			}
		}
		t.Fatalf("no task for %s", name)
		return nil
	}
	ctx := context.Background()
	done := make(chan error, 1)
	release := sync.OnceFunc(func() { close(slow.held) })
	t.Cleanup(release)
	go func() { done <- task("bitfinex")(ctx) }()
	<-slow.entered
	for _, price := range []string{"65000", "65005"} {
		fast.price = price
		testutil.MustExec(t, db, `UPDATE market_rate_provider_polls SET last_attempt_at = clock_timestamp() - interval '1 hour',
			next_poll_at = clock_timestamp() - interval '1 second' WHERE provider = 'kraken'`)
		if err := task("kraken")(ctx); err != nil {
			t.Fatal(err)
		}
		listed, err := store.List(ctx, []string{"btc"}, rates.DefaultPolicy())
		if err != nil || len(listed) != 1 || listed[0].Price == nil || listed[0].Price.String() != price {
			t.Fatalf("while Bitfinex hangs, Kraken's poll left %+v, %v; want its price %s", listed, err, price)
		}
	}
	select {
	case err := <-done:
		t.Fatalf("the held provider's task ended early: %v", err)
	default:
	}
	release()
	if err := <-done; err != nil {
		t.Fatalf("the released provider's poll: %v", err)
	}
}
