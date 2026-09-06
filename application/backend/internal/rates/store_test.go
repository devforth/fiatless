package rates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fiatless/internal/constants"
	appdb "fiatless/internal/db"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start rates postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

func TestMarketRateMigrationSeedsStarterCoinsAndPreservesOverrides(t *testing.T) {
	owner := testutil.NewPostgresDB(t)
	if err := owner.Transaction(func(tx *gorm.DB) error {
		return tx.Exec(testutil.ConcatenatedDownMigrationsFrom(t, 13)).Error
	}); err != nil {
		t.Fatal(err)
	}
	rateExec(t, owner, `INSERT INTO coins (id, code, name, symbol, meta) VALUES
		('d98a87b3-39c5-5d08-9340-032cc013bd6f', 'btc', 'Bitcoin', 'BTC', '{"operator":"kept"}'),
		('88364724-5ad8-55af-8b20-b32f2a09c820', 'eth', 'Ethereum', 'ETH', '{"rate_sources":{}}'),
		(?, 'trx', 'Custom coin', 'TRX', NULL)`, uuid.New())
	migration, err := os.ReadFile(filepath.Join(testutil.MigrationsDir(t), "13_market_rates_with_shared_polling.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	rateExec(t, owner, string(migration))
	var got struct {
		BTCInitialized  bool
		ETHUntouched    bool
		CustomUntouched bool
	}
	if err := owner.Raw(`SELECT
		(SELECT meta->'rate_sources'->>'kraken' = 'XXBTZUSD' AND meta->>'operator' = 'kept'
		 FROM coins WHERE code = 'btc') AS btc_initialized,
		(SELECT meta = '{"rate_sources":{}}'::jsonb FROM coins WHERE code = 'eth') AS eth_untouched,
		(SELECT meta IS NULL FROM coins WHERE code = 'trx') AS custom_untouched`).Scan(&got).Error; err != nil {
		t.Fatal(err)
	}
	if !got.BTCInitialized || !got.ETHUntouched || !got.CustomUntouched {
		t.Fatalf("upgrade initializer changed operator configuration or missed starter mapping: %#v", got)
	}
}

func TestMarketRateMigrationMatchesStarterMetadata(t *testing.T) {
	owner := testutil.NewPostgresDB(t)
	if err := owner.Transaction(func(tx *gorm.DB) error {
		return tx.Exec(testutil.ConcatenatedDownMigrationsFrom(t, 13)).Error
	}); err != nil {
		t.Fatal(err)
	}
	for _, coin := range constants.Coins {
		rateExec(t, owner, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, ?, ?)`,
			coin.CoinID(), coin.Code, coin.Name, coin.Symbol)
	}
	migration, err := os.ReadFile(filepath.Join(testutil.MigrationsDir(t), "13_market_rates_with_shared_polling.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	rateExec(t, owner, string(migration))
	for _, coin := range constants.Coins {
		var raw []byte
		if err := owner.Raw(`SELECT meta->'rate_sources' FROM coins WHERE id = ?`, coin.CoinID()).Row().Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var sources map[string]string
		if err := json.Unmarshal(raw, &sources); err != nil || !maps.Equal(sources, coin.RateSources) {
			t.Fatalf("%s migration mappings differ from starter metadata: %v, %v", coin.Code, sources, err)
		}
	}
}

func rateStoreFixture(t *testing.T) (*Store, *gorm.DB, uuid.UUID) {
	t.Helper()
	owner := testutil.NewPostgresDB(t)
	coinID := uuid.New()
	if err := owner.Exec(`INSERT INTO coins (id, code, name, symbol, meta)
		VALUES (?, 'btc', 'Bitcoin', 'BTC',
		'{"rate_sources":{"kraken":"XXBTZUSD","bitfinex":"tBTCUSD","coinranking":"Qwsogvtv82FCd"}}')`, coinID).Error; err != nil {
		t.Fatal(err)
	}
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, owner, testutil.PostgresRuntimeRole)),
		&gorm.Config{Logger: appdb.Logger().LogMode(gormlogger.Error)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db, err := runtime.DB(); err == nil {
			_ = db.Close()
		}
	})
	store, err := NewStore(runtime)
	if err != nil {
		t.Fatal(err)
	}
	return store, owner, coinID
}

func rateExec(t *testing.T, db *gorm.DB, sql string, args ...any) {
	t.Helper()
	if err := db.Exec(sql, args...).Error; err != nil {
		t.Fatal(err)
	}
}

func rateObservation(provider, price string) Observation {
	return Observation{
		CoinCode: "btc", Provider: provider, Instrument: "XXBTZUSD", QuoteCurrency: "USD",
		Price: decimal.RequireFromString(price), ReceivedAt: time.Now().UTC(),
	}
}

func ratePollDue(t *testing.T, db *gorm.DB, provider string) {
	t.Helper()
	rateExec(t, db, `UPDATE market_rate_provider_polls
		SET last_attempt_at = clock_timestamp() - interval '1 hour',
		    next_poll_at = clock_timestamp() - interval '1 second' WHERE provider = ?`, provider)
}

func TestStoreDiscoversCoinsAddedAfterStartup(t *testing.T) {
	store, owner, _ := rateStoreFixture(t)
	ctx := context.Background()
	rows, err := store.List(ctx, nil, DefaultPolicy())
	if err != nil || len(rows) != 1 || rows[0].CoinCode != "btc" {
		t.Fatalf("initial coin registry: %#v, %v", rows, err)
	}
	provider := storeTestProvider{name: "kraken", fetch: func(_ context.Context, assets []Asset) ([]Observation, error) {
		if len(assets) != 1 || assets[0].CoinCode != "btc" {
			return nil, errors.New("unexpected initial coin selection")
		}
		return []Observation{rateObservation("kraken", "65000")}, nil
	}}
	if err := store.Collect(ctx, []Provider{provider}); err != nil {
		t.Fatal(err)
	}
	coinID := uuid.New()
	rateExec(t, owner, `INSERT INTO coins (id, code, name, symbol)
		VALUES (?, 'doge', 'Dogecoin', 'DOGE')`, coinID)
	rows, err = store.List(ctx, nil, DefaultPolicy())
	if err != nil || len(rows) != 2 || rows[1].CoinCode != "doge" || rows[1].CoinID != coinID || rows[1].Status != "unavailable" {
		t.Fatalf("new registry coin requires a code change or restart: %#v, %v", rows, err)
	}
	rateExec(t, owner, `UPDATE coins SET meta = '{"rate_sources":{"kraken":"XDGUSD"}}' WHERE id = ?`, coinID)
	provider.fetch = func(_ context.Context, assets []Asset) ([]Observation, error) {
		for _, asset := range assets {
			if asset.CoinCode == "doge" && asset.Instrument == "XDGUSD" {
				o := rateObservation("kraken", "0.125")
				o.CoinCode, o.Instrument = asset.CoinCode, asset.Instrument
				return []Observation{o}, nil
			}
		}
		return nil, errors.New("new mapping not passed to provider")
	}
	ratePollDue(t, owner, "kraken")
	if err := store.Collect(ctx, []Provider{provider}); err != nil {
		t.Fatal(err)
	}
	rows, err = store.List(ctx, []string{"doge"}, DefaultPolicy())
	if err != nil || len(rows) != 1 || rows[0].Price == nil || rows[0].Price.String() != "0.125" {
		t.Fatalf("dynamic coin price unavailable: %#v, %v", rows, err)
	}
}

func TestStoreMappingChangesInvalidateStoredAndInflightQuotes(t *testing.T) {
	for name, metadata := range map[string]string{
		"edited":  `{"rate_sources":{"kraken":"XBTUSD"}}`,
		"removed": `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			store, owner, coinID := rateStoreFixture(t)
			ctx := context.Background()
			first, claimed, err := store.claim(ctx, "kraken")
			if err != nil || !claimed {
				t.Fatalf("initial claim: %v, %v", claimed, err)
			}
			original := rateObservation("kraken", "65000")
			sourceTime := original.ReceivedAt.Add(-10 * time.Second).Truncate(time.Microsecond)
			original.SourceUpdatedAt = &sourceTime
			if err := store.finish(ctx, first, []Observation{original}, nil); err != nil {
				t.Fatal(err)
			}
			ratePollDue(t, owner, "kraken")
			inflight, claimed, err := store.claim(ctx, "kraken")
			if err != nil || !claimed {
				t.Fatalf("inflight claim: %v, %v", claimed, err)
			}
			assets, err := store.selectAssets(ctx, inflight)
			if err != nil || len(assets) != 1 || assets[0].Instrument != "XXBTZUSD" {
				t.Fatalf("inflight selection: %#v, %v", assets, err)
			}
			rateExec(t, owner, `UPDATE coins SET meta = ?::jsonb WHERE id = ?`, metadata, coinID)
			rows, err := store.List(ctx, []string{"btc"}, DefaultPolicy())
			if err != nil || len(rows) != 1 || rows[0].Price != nil || rows[0].Status != "unavailable" {
				t.Fatalf("outdated mapping still prices coin: %#v, %v", rows, err)
			}
			var providerErr *ProviderError
			if err := store.finish(ctx, inflight, []Observation{rateObservation("kraken", "1")}, nil); !errors.As(err, &providerErr) {
				t.Fatalf("mapping changed during fetch but its old quote was accepted: %v", err)
			}
			var price string
			if err := owner.Raw(`SELECT price::text FROM market_rate_observations WHERE coin_id = ?`, coinID).Scan(&price).Error; err != nil || price != "65000" {
				t.Fatalf("inflight stale mapping overwrote observation: %s, %v", price, err)
			}
			if name == "edited" {
				ratePollDue(t, owner, "kraken")
				replacement, claimed, err := store.claim(ctx, "kraken")
				if err != nil || !claimed {
					t.Fatalf("replacement claim: %v, %v", claimed, err)
				}
				current := rateObservation("kraken", "66000")
				current.Instrument = "XBTUSD"
				older := sourceTime.Add(-time.Second)
				current.SourceUpdatedAt = &older
				if err := store.finish(ctx, replacement, []Observation{current}, nil); err != nil {
					t.Fatal(err)
				}
				rows, err = store.List(ctx, []string{"btc"}, DefaultPolicy())
				if err != nil || len(rows) != 1 || rows[0].Price == nil || rows[0].Price.String() != "66000" ||
					len(rows[0].Observations) != 1 || rows[0].Observations[0].Instrument != "XBTUSD" ||
					rows[0].AsOf == nil || !rows[0].AsOf.Equal(older) {
					t.Fatalf("new instrument could not replace a newer timestamp from the old market: %#v, %v", rows, err)
				}
			}
		})
	}
}

func TestStoreRejectsDuplicateInstrumentsAcrossTheWholeRegistry(t *testing.T) {
	store, owner, coinID := rateStoreFixture(t)
	ctx := context.Background()
	first, claimed, err := store.claim(ctx, "kraken")
	if err != nil || !claimed {
		t.Fatalf("initial claim: %v, %v", claimed, err)
	}
	if err := store.finish(ctx, first, []Observation{rateObservation("kraken", "65000")}, nil); err != nil {
		t.Fatal(err)
	}
	for i := range 9 {
		rateExec(t, owner, `INSERT INTO coins (id, code, name, symbol, meta)
			VALUES (?, ?, 'Other coin', 'OTH', jsonb_build_object('rate_sources', jsonb_build_object('kraken', ?::text)))`,
			uuid.New(), fmt.Sprintf("m-%02d", i), fmt.Sprintf("OTH%02dUSD", i))
	}
	rateExec(t, owner, `INSERT INTO coins (id, code, name, symbol, meta)
		VALUES (?, '', 'Empty code', 'EMPTY', '{"rate_sources":{"kraken":"EMPTYUSD"}}')`, uuid.New())
	ratePollDue(t, owner, "kraken")
	inflight, claimed, err := store.claim(ctx, "kraken")
	if err != nil || !claimed {
		t.Fatalf("inflight claim: %v, %v", claimed, err)
	}
	selected, err := store.selectAssets(ctx, inflight)
	if err != nil || len(selected) != 8 || selected[0].CoinCode != "btc" {
		t.Fatalf("empty registry code poisoned selection: %#v, %v", selected, err)
	}
	// This collision is beyond the first batch: filtering only fetched rows misses it.
	rateExec(t, owner, `INSERT INTO coins (id, code, name, symbol, meta)
		VALUES (?, 'zz-duplicate', 'Duplicate', 'DUP', '{"rate_sources":{"kraken":"XXBTZUSD"}}')`, uuid.New())
	rows, err := store.List(ctx, []string{"btc", "zz-duplicate"}, DefaultPolicy())
	if err != nil || len(rows) != 2 || rows[0].Price != nil || rows[1].Price != nil {
		t.Fatalf("ambiguous instrument still prices a coin: %#v, %v", rows, err)
	}
	var providerErr *ProviderError
	if err := store.finish(ctx, inflight, []Observation{rateObservation("kraken", "1")}, nil); !errors.As(err, &providerErr) {
		t.Fatalf("inflight quote ignored new registry ambiguity: %v", err)
	}
	var price string
	if err := owner.Raw(`SELECT price::text FROM market_rate_observations WHERE coin_id = ?`, coinID).Scan(&price).Error; err != nil || price != "65000" {
		t.Fatalf("ambiguous result was published: %s, %v", price, err)
	}
	rateExec(t, owner, `UPDATE market_rate_provider_polls SET last_coin_code = NULL WHERE provider = 'kraken'`)
	var selectionErr error
	provider := storeTestProvider{name: "kraken", fetch: func(_ context.Context, assets []Asset) ([]Observation, error) {
		for _, asset := range assets {
			if asset.CoinCode == "" || asset.CoinCode == "btc" || asset.CoinCode == "zz-duplicate" {
				selectionErr = fmt.Errorf("invalid or globally ambiguous mapping reached provider: %#v", asset)
			}
		}
		return nil, &ProviderError{Code: "request_timeout"}
	}}
	for range 2 {
		ratePollDue(t, owner, "kraken")
		if err := store.Collect(ctx, []Provider{provider}); !errors.As(err, &providerErr) || selectionErr != nil {
			t.Fatalf("registry filtering failed: collect=%v selection=%v", err, selectionErr)
		}
	}
}

func TestStorePreservesReceiptAgeAndRejectsInvalidTimestamps(t *testing.T) {
	store, owner, _ := rateStoreFixture(t)
	ctx := context.Background()
	stale := rateObservation("kraken", "65000")
	stale.ReceivedAt = time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Microsecond)
	first, claimed, err := store.claim(ctx, "kraken")
	if err != nil || !claimed {
		t.Fatalf("claim: %v, %v", claimed, err)
	}
	if err := store.finish(ctx, first, []Observation{stale}, nil); err != nil {
		t.Fatal(err)
	}
	rows, err := store.List(ctx, []string{"btc"}, DefaultPolicy())
	if err != nil || len(rows) != 1 || rows[0].Status != "stale" || rows[0].Price != nil {
		t.Fatalf("saving an old receipt made it fresh: %#v, %v", rows, err)
	}
	zeroReceipt, futureReceipt, futureSource := rateObservation("kraken", "1"), rateObservation("kraken", "1"), rateObservation("kraken", "1")
	zeroReceipt.ReceivedAt = time.Time{}
	futureReceipt.ReceivedAt = time.Now().Add(time.Hour)
	futureSource.SourceUpdatedAt = &futureReceipt.ReceivedAt
	for _, invalid := range []Observation{zeroReceipt, futureReceipt, futureSource} {
		ratePollDue(t, owner, "kraken")
		claim, claimed, err := store.claim(ctx, "kraken")
		if err != nil || !claimed {
			t.Fatalf("claim: %v, %v", claimed, err)
		}
		var providerErr *ProviderError
		if err := store.finish(ctx, claim, []Observation{invalid}, nil); !errors.As(err, &providerErr) {
			t.Fatalf("invalid timestamp was normalized into a valid quote: %v", err)
		}
	}
	var received time.Time
	if err := owner.Raw(`SELECT received_at FROM market_rate_observations WHERE provider = 'kraken'`).Scan(&received).Error; err != nil || !received.Equal(stale.ReceivedAt) {
		t.Fatalf("original receipt changed: %v, %v", received, err)
	}
}

func TestStoreDisposableObservationsDoNotPreventCoinDeletion(t *testing.T) {
	store, owner, coinID := rateStoreFixture(t)
	ctx := context.Background()
	claim, claimed, err := store.claim(ctx, "kraken")
	if err != nil || !claimed {
		t.Fatalf("claim: %v, %v", claimed, err)
	}
	if err := store.finish(ctx, claim, []Observation{rateObservation("kraken", "65000")}, nil); err != nil {
		t.Fatal(err)
	}
	rateExec(t, owner, `DELETE FROM coins WHERE id = ?`, coinID)
	var count int64
	if err := owner.Table("market_rate_observations").Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("coin deletion left disposable quotes behind: %d, %v", count, err)
	}
	if _, err := store.List(ctx, []string{"btc"}, DefaultPolicy()); !errors.Is(err, ErrUnknownCoin) {
		t.Fatalf("deleted coin still appears in rate registry: %v", err)
	}
}

func TestStoreRoundTripsExactPricesAndMakesMissingOrStaleRatesUnusable(t *testing.T) {
	store, owner, coinID := rateStoreFixture(t)
	ctx := context.Background()
	const price = "67234.12345678901234567890123456789"
	claim, claimed, err := store.claim(ctx, "kraken")
	if err != nil || !claimed {
		t.Fatalf("claim: %v, %v", claimed, err)
	}
	if err := store.finish(ctx, claim, []Observation{rateObservation("kraken", price)}, nil); err != nil {
		t.Fatal(err)
	}
	rateExec(t, owner, `INSERT INTO coins (id, code, name, symbol)
		VALUES (?, 'trx', 'Tron', 'TRX')`, uuid.New())
	rows, err := store.List(ctx, []string{"trx", "btc"}, DefaultPolicy())
	if err != nil || len(rows) != 2 {
		t.Fatalf("list: %#v, %v", rows, err)
	}
	btc, trx := rows[0], rows[1]
	if btc.CoinCode != "btc" || btc.CoinID != coinID || btc.Price == nil || btc.Price.String() != price || btc.SourceCount != 1 {
		t.Fatalf("exact BTC price did not survive PostgreSQL: %#v", btc)
	}
	if trx.CoinCode != "trx" || trx.Price != nil || trx.Status != "unavailable" || trx.UsableForQuote {
		t.Fatalf("missing rate presented as available: %#v", trx)
	}
	if _, err := store.List(ctx, []string{"not-registered"}, DefaultPolicy()); !errors.Is(err, ErrUnknownCoin) {
		t.Fatalf("unregistered coin was accepted: %v", err)
	}
	// A freshly received response carrying an old market timestamp remains old.
	rateExec(t, owner, `UPDATE market_rate_observations
		SET source_updated_at = clock_timestamp() - interval '10 minutes',
		    received_at = clock_timestamp() WHERE coin_id = ?`, coinID)
	rows, err = store.List(ctx, []string{"btc"}, DefaultPolicy())
	if err != nil || len(rows) != 1 || rows[0].Price != nil || rows[0].Status != "stale" || rows[0].UsableForQuote {
		t.Fatalf("stale source was made fresh by receipt: %#v, %v", rows, err)
	}
}

func TestStoreRejectsExpiredPollAndAllowsItsReplacement(t *testing.T) {
	store, owner, _ := rateStoreFixture(t)
	ctx := context.Background()
	old, claimed, err := store.claim(ctx, "kraken")
	if err != nil || !claimed {
		t.Fatalf("initial claim: %v, %v", claimed, err)
	}
	rateExec(t, owner, `UPDATE market_rate_provider_polls
		SET last_attempt_at = clock_timestamp() - interval '10 minutes',
		    lease_expires_at = clock_timestamp() - interval '1 second',
		    next_poll_at = clock_timestamp() - interval '1 second' WHERE provider = 'kraken'`)
	if err := store.finish(ctx, old, []Observation{rateObservation("kraken", "1")}, nil); !errors.Is(err, errPollLeaseLost) {
		t.Fatalf("expired lease can publish before replacement: %v", err)
	}
	var count int64
	if err := owner.Table("market_rate_observations").Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("expired worker published observations: %d, %v", count, err)
	}
	current, claimed, err := store.claim(ctx, "kraken")
	if err != nil || !claimed || current.Fence <= old.Fence {
		t.Fatalf("replacement claim: %#v, %v, %v", current, claimed, err)
	}
	if err := store.finish(ctx, old, []Observation{rateObservation("kraken", "1")}, nil); !errors.Is(err, errPollLeaseLost) {
		t.Fatalf("expired worker can publish: %v", err)
	}
	if err := store.finish(ctx, current, []Observation{rateObservation("kraken", "65000")}, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.finish(ctx, old, nil, &ProviderError{Code: "timeout"}); !errors.Is(err, errPollLeaseLost) {
		t.Fatalf("expired worker can overwrite replacement status: %v", err)
	}
	rows, err := store.List(ctx, []string{"btc"}, DefaultPolicy())
	if err != nil || len(rows) != 1 || rows[0].Price == nil || rows[0].Price.String() != "65000" {
		t.Fatalf("replacement quote missing: %#v, %v", rows, err)
	}
}

func TestStoreDoesNotRefreshReplayedOrOlderSourceTimestamps(t *testing.T) {
	store, owner, coinID := rateStoreFixture(t)
	ctx := context.Background()
	sourceTime := time.Now().UTC().Add(-30 * time.Second).Truncate(time.Microsecond)
	receivedTime := sourceTime.Add(5 * time.Second)
	initial, claimed, err := store.claim(ctx, "kraken")
	if err != nil || !claimed {
		t.Fatalf("initial claim: %v, %v", claimed, err)
	}
	observation := rateObservation("kraken", "65000")
	observation.SourceUpdatedAt = &sourceTime
	if err := store.finish(ctx, initial, []Observation{observation}, nil); err != nil {
		t.Fatal(err)
	}
	rateExec(t, owner, `UPDATE market_rate_observations SET received_at = ? WHERE coin_id = ?`, receivedTime, coinID)
	older := sourceTime.Add(-time.Second)
	for _, timestamp := range []*time.Time{&sourceTime, &older, nil} {
		rateExec(t, owner, `UPDATE market_rate_provider_polls
			SET last_attempt_at = clock_timestamp() - interval '10 minutes',
			    next_poll_at = clock_timestamp() - interval '1 second' WHERE provider = 'kraken'`)
		claim, claimed, err := store.claim(ctx, "kraken")
		if err != nil || !claimed {
			t.Fatalf("claim: %v, %v", claimed, err)
		}
		observation := rateObservation("kraken", "1")
		observation.SourceUpdatedAt = timestamp
		if err := store.finish(ctx, claim, []Observation{observation}, nil); err != nil {
			t.Fatal(err)
		}
		var stored struct {
			Price      string
			ReceivedAt time.Time
		}
		if err := owner.Raw(`SELECT price::text, received_at FROM market_rate_observations
			WHERE coin_id = ? AND provider = 'kraken'`, coinID).Scan(&stored).Error; err != nil {
			t.Fatal(err)
		}
		if stored.Price != "65000" || !stored.ReceivedAt.Equal(receivedTime) {
			t.Fatalf("replayed source overwrote incumbent: %#v", stored)
		}
	}
}

func TestStoreHonorsProviderCadencesAndRetryAfter(t *testing.T) {
	store, owner, _ := rateStoreFixture(t)
	ctx := context.Background()
	// Claiming also proves the schema admits each provider name: the poll row's
	// CHECK is the only place the set of implemented venues is written down.
	for provider, minimum := range map[string]float64{"kraken": 59, "bitfinex": 59, "bitstamp": 59, "gemini": 59, "coinranking": 599} {
		claim, claimed, err := store.claim(ctx, provider)
		if err != nil || !claimed {
			t.Fatalf("%s claim: %v, %v", provider, claimed, err)
		}
		var delay float64
		if err := owner.Raw(`SELECT EXTRACT(EPOCH FROM next_poll_at - last_attempt_at)
			FROM market_rate_provider_polls WHERE provider = ?`, provider).Scan(&delay).Error; err != nil || delay < minimum {
			t.Fatalf("%s interval %v, %v", provider, delay, err)
		}
		var providerErr *ProviderError
		if err := store.finish(ctx, claim, nil, &ProviderError{Code: "rate_limited", RetryAfter: 15 * time.Minute}); !errors.As(err, &providerErr) || providerErr.Code != "rate_limited" {
			t.Fatalf("fetch failure was not returned after storing backoff: %v", err)
		}
		if err := owner.Raw(`SELECT EXTRACT(EPOCH FROM next_poll_at - clock_timestamp())
			FROM market_rate_provider_polls WHERE provider = ?`, provider).Scan(&delay).Error; err != nil || delay < 895 {
			t.Fatalf("%s ignored Retry-After: %v, %v", provider, delay, err)
		}
		if _, claimed, err := store.claim(ctx, provider); err != nil || claimed {
			t.Fatalf("%s claimed during backoff: %v, %v", provider, claimed, err)
		}
	}
	statuses, err := store.ProviderStatuses(ctx)
	if err != nil || len(statuses) != 5 {
		t.Fatalf("provider statuses: %#v, %v", statuses, err)
	}
	for _, status := range statuses {
		if status.LastErrorCode != "rate_limited" || status.ConsecutiveFailures != 1 || status.LastSuccessAt != nil {
			t.Fatalf("failure status is inaccurate: %#v", status)
		}
	}
}

func TestStorePricesHaveRestrictedGrantsAndDatabaseConstraints(t *testing.T) {
	store, owner, coinID := rateStoreFixture(t)
	ctx := context.Background()
	claim, claimed, err := store.claim(ctx, "kraken")
	if err != nil || !claimed {
		t.Fatalf("claim: %v, %v", claimed, err)
	}
	if err := store.finish(ctx, claim, []Observation{rateObservation("kraken", "65000")}, nil); err != nil {
		t.Fatal(err)
	}
	testutil.WithPostgresRole(t, owner, testutil.PostgresAdminRole, func(db *gorm.DB) {
		for _, table := range []string{"market_rate_observations", "market_rate_provider_polls"} {
			var count int64
			if err := db.Table(table).Count(&count).Error; err != nil || count == 0 {
				t.Fatalf("admin cannot read %s: %d, %v", table, count, err)
			}
			if err := db.Exec("DELETE FROM " + table).Error; err == nil {
				t.Fatalf("admin can delete %s", table)
			}
		}
		if err := db.Exec(`UPDATE market_rate_observations SET price = 1`).Error; err == nil {
			t.Fatal("admin can rewrite market prices")
		}
	})
	testutil.WithPostgresRole(t, owner, testutil.PostgresRuntimeRole, func(db *gorm.DB) {
		for _, value := range []string{"NaN", "Infinity", "-Infinity", "0", "-1"} {
			if err := db.Exec(`UPDATE market_rate_observations SET price = ?::numeric WHERE coin_id = ?`, value, coinID).Error; err == nil {
				t.Fatalf("database accepts invalid price %s", value)
			}
		}
		if err := db.Exec(`UPDATE market_rate_observations SET quote_currency = 'USDT'`).Error; err == nil {
			t.Fatal("database accepts USDT as a USD quote")
		}
		if err := db.Exec(`DELETE FROM market_rate_observations`).Error; err == nil {
			t.Fatal("runtime can delete observations")
		}
	})
}

type storeTestProvider struct {
	name  string
	fetch func(context.Context, []Asset) ([]Observation, error)
}

func (p storeTestProvider) Name() string { return p.name }
func (p storeTestProvider) Fetch(ctx context.Context, assets []Asset) ([]Observation, error) {
	return p.fetch(ctx, assets)
}

func TestCollectorRotatesConfiguredAssetsDespiteFailedPolls(t *testing.T) {
	for provider, limit := range map[string]int{"kraken": 8, "bitfinex": 7, "coinranking": 50} {
		t.Run(provider, func(t *testing.T) {
			store, owner, _ := rateStoreFixture(t)
			for i := range limit + 3 {
				instrument := fmt.Sprintf("TST%02dUSD", i)
				if provider == "bitfinex" {
					instrument = "t" + instrument
				}
				rateExec(t, owner, `INSERT INTO coins (id, code, name, symbol, meta)
					VALUES (?, ?, 'Test asset', 'TST',
					jsonb_build_object('rate_sources', jsonb_build_object(?::text, ?::text)))`,
					uuid.New(), fmt.Sprintf("asset-%02d", i), provider, instrument)
			}
			seen := make(map[string]bool)
			var selectionErr error
			source := storeTestProvider{name: provider, fetch: func(_ context.Context, assets []Asset) ([]Observation, error) {
				if len(assets) == 0 || len(assets) > limit {
					selectionErr = fmt.Errorf("batch size %d exceeds provider cap %d", len(assets), limit)
					return nil, selectionErr
				}
				var cursor string
				if err := owner.Raw(`SELECT last_coin_code FROM market_rate_provider_polls WHERE provider = ?`, provider).Scan(&cursor).Error; err != nil {
					selectionErr = err
				} else if cursor != assets[len(assets)-1].CoinCode {
					selectionErr = fmt.Errorf("cursor %q not advanced before fetching %#v", cursor, assets)
				}
				for _, asset := range assets {
					seen[asset.CoinCode] = true
				}
				return nil, &ProviderError{Code: "request_timeout"}
			}}
			for range 2 {
				ratePollDue(t, owner, provider)
				// A new Store shares only the database with the previous attempt.
				replica, err := NewStore(store.db)
				if err != nil {
					t.Fatal(err)
				}
				var providerErr *ProviderError
				if err := replica.Collect(context.Background(), []Provider{source}); !errors.As(err, &providerErr) || selectionErr != nil {
					t.Fatalf("rotation failed: collect=%v selection=%v", err, selectionErr)
				}
			}
			if len(seen) != limit+4 || !seen["btc"] {
				t.Fatalf("failed assets starved later configured coins: saw %d of %d, BTC=%v", len(seen), limit+4, seen["btc"])
			}
			var count int64
			if err := owner.Table("market_rate_observations").Count(&count).Error; err != nil || count != 0 {
				t.Fatalf("rotation unexpectedly depended on saved quotes: %d, %v", count, err)
			}
		})
	}
}

func TestCollectorCoordinatesConcurrentReplicas(t *testing.T) {
	store, _, _ := rateStoreFixture(t)
	var calls atomic.Int32
	provider := storeTestProvider{name: "kraken", fetch: func(context.Context, []Asset) ([]Observation, error) {
		calls.Add(1)
		return []Observation{rateObservation("kraken", "65000")}, nil
	}}
	const replicas = 12
	start := make(chan struct{})
	errors := make(chan error, replicas)
	var workers sync.WaitGroup
	for range replicas {
		replica, err := NewStore(store.db)
		if err != nil {
			t.Fatal(err)
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			errors <- replica.Collect(context.Background(), []Provider{provider})
		}()
	}
	close(start)
	workers.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("one due provider fetched %d times across replicas", calls.Load())
	}
}

func TestCollectorKeepsValidPartialResultsAndDoesNotRefreshMissingQuotes(t *testing.T) {
	store, owner, _ := rateStoreFixture(t)
	ctx := context.Background()
	provider := storeTestProvider{name: "kraken", fetch: func(context.Context, []Asset) ([]Observation, error) {
		invalid := rateObservation("kraken", "-1")
		invalid.CoinCode = "trx"
		return []Observation{rateObservation("kraken", "65000"), invalid}, nil
	}}
	var providerErr *ProviderError
	if err := store.Collect(ctx, []Provider{provider}); !errors.As(err, &providerErr) {
		t.Fatalf("partial validation failure was hidden: %v", err)
	}
	var before time.Time
	if err := owner.Raw(`SELECT received_at FROM market_rate_observations WHERE provider = 'kraken'`).Scan(&before).Error; err != nil || before.IsZero() {
		t.Fatalf("valid partial result discarded: %v, %v", before, err)
	}
	var count int64
	if err := owner.Table("market_rate_observations").Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("invalid quote persisted: %d, %v", count, err)
	}
	rateExec(t, owner, `UPDATE market_rate_provider_polls
		SET last_attempt_at = clock_timestamp() - interval '10 minutes',
		    next_poll_at = clock_timestamp() - interval '1 second' WHERE provider = 'kraken'`)
	provider.fetch = func(context.Context, []Asset) ([]Observation, error) {
		return nil, &ProviderError{Code: "timeout"}
	}
	if err := store.Collect(ctx, []Provider{provider}); err == nil {
		t.Fatal("fetch failure was hidden")
	}
	var after time.Time
	if err := owner.Raw(`SELECT received_at FROM market_rate_observations WHERE provider = 'kraken'`).Scan(&after).Error; err != nil || !after.Equal(before) {
		t.Fatalf("failed poll refreshed the previous quote: before=%v after=%v err=%v", before, after, err)
	}
	rateExec(t, owner, `UPDATE market_rate_provider_polls
		SET last_attempt_at = clock_timestamp() - interval '10 minutes',
		    next_poll_at = clock_timestamp() - interval '1 second' WHERE provider = 'kraken'`)
	provider.fetch = func(context.Context, []Asset) ([]Observation, error) {
		return []Observation{rateObservation("kraken", "66000")}, &ProviderError{Code: "invalid_response"}
	}
	if err := store.Collect(ctx, []Provider{provider}); !errors.As(err, &providerErr) || providerErr.Code != "invalid_response" {
		t.Fatalf("partial fetch failure was hidden: %v", err)
	}
	var stored struct {
		Price      string
		ReceivedAt time.Time
	}
	if err := owner.Raw(`SELECT price::text, received_at FROM market_rate_observations
		WHERE provider = 'kraken'`).Scan(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Price != "66000" || !stored.ReceivedAt.After(after) {
		t.Fatalf("fetch error discarded its valid partial quote: %#v", stored)
	}
}
