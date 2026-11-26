package rates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/constants"
	appdb "fiatless/internal/db"
	"fiatless/internal/tasks"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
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

// An upgraded install reaches the seeds' mappings: migration 13's starter set and every repair after it.
func TestMarketRateMigrationsMatchStarterMetadata(t *testing.T) {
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
	for _, migration := range upMigrationsFrom(t, 13) {
		rateExec(t, owner, migration)
	}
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

// The up migrations from version, in order, as golang-migrate applies them.
func upMigrationsFrom(t *testing.T, version int) []string {
	t.Helper()
	dir := testutil.MigrationsDir(t)
	names, err := filepath.Glob(filepath.Join(dir, "*.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	byVersion := map[int]string{}
	for _, name := range names {
		number, err := strconv.Atoi(strings.SplitN(filepath.Base(name), "_", 2)[0])
		if err != nil {
			t.Fatal(err)
		}
		if number >= version {
			byVersion[number] = name
		}
	}
	var bodies []string
	for _, number := range slices.Sorted(maps.Keys(byVersion)) {
		body, err := os.ReadFile(byVersion[number])
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, string(body))
	}
	return bodies
}

func rateStoreFixture(t *testing.T) (*Store, *gorm.DB, uuid.UUID) {
	t.Helper()
	owner := testutil.NewPostgresDB(t)
	coinID := uuid.New()
	if err := owner.Exec(`INSERT INTO coins (id, code, name, symbol, meta)
		VALUES (?, 'btc', 'Bitcoin', 'BTC',
		'{"rate_sources":{"kraken":"XXBTZUSD","bitfinex":"tBTCUSD","btse":"BTC-USD"}}')`, coinID).Error; err != nil {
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
	if err := store.Collect(ctx, []Provider{provider}, DefaultPolicy()); err != nil {
		t.Fatal(err)
	}
	coinID := uuid.New()
	rateExec(t, owner, `INSERT INTO coins (id, code, name, symbol)
		VALUES (?, 'doge', 'Dogecoin', 'DOGE')`, coinID)
	rows, err = store.List(ctx, nil, DefaultPolicy())
	if err != nil || len(rows) != 2 || rows[1].CoinCode != "doge" || rows[1].Status != "unavailable" {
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
	if err := store.Collect(ctx, []Provider{provider}, DefaultPolicy()); err != nil {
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
			if err := store.finish(ctx, first, []Observation{original}, nil, DefaultPolicy()); err != nil {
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
			if err := store.finish(ctx, inflight, []Observation{rateObservation("kraken", "1")}, nil, DefaultPolicy()); !errors.As(err, &providerErr) {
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
				if err := store.finish(ctx, replacement, []Observation{current}, nil, DefaultPolicy()); err != nil {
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
	if err := store.finish(ctx, first, []Observation{rateObservation("kraken", "65000")}, nil, DefaultPolicy()); err != nil {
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
	if err := store.finish(ctx, inflight, []Observation{rateObservation("kraken", "1")}, nil, DefaultPolicy()); !errors.As(err, &providerErr) {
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
		if err := store.Collect(ctx, []Provider{provider}, DefaultPolicy()); !errors.As(err, &providerErr) || selectionErr != nil {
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
	if err := store.finish(ctx, first, []Observation{stale}, nil, DefaultPolicy()); err != nil {
		t.Fatal(err)
	}
	rows, err := store.List(ctx, []string{"btc"}, DefaultPolicy())
	if err != nil || len(rows) != 1 || rows[0].Status != "stale" || rows[0].Price != nil {
		t.Fatalf("saving an old receipt made it fresh: %#v, %v", rows, err)
	}
	var original time.Time
	if err := owner.Raw(`SELECT received_at FROM market_rate_observations WHERE provider = 'kraken'`).Scan(&original).Error; err != nil {
		t.Fatal(err)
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
		if err := store.finish(ctx, claim, []Observation{invalid}, nil, DefaultPolicy()); !errors.As(err, &providerErr) {
			t.Fatalf("invalid timestamp was normalized into a valid quote: %v", err)
		}
	}
	var received time.Time
	if err := owner.Raw(`SELECT received_at FROM market_rate_observations WHERE provider = 'kraken'`).Scan(&received).Error; err != nil || !received.Equal(original) {
		t.Fatalf("original receipt changed: %v, %v", received, err)
	}
}

// The exchange agrees with the database and the host is an hour off: a fresh trade is a fresh rate either way.
func TestAReceiptStampedByASkewedHostKeepsItsAgeOnTheDatabaseClock(t *testing.T) {
	for name, skew := range map[string]time.Duration{"host ahead": -time.Hour, "host behind": time.Hour} {
		t.Run(name, func(t *testing.T) {
			_, owner, _ := rateStoreFixture(t)
			db := testutil.SkewedClockDB(t, owner, testutil.PostgresRuntimeRole, skew)
			store, err := NewStore(db)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			var databaseNow time.Time
			if err := db.Raw(`SELECT clock_timestamp()`).Scan(&databaseNow).Error; err != nil {
				t.Fatal(err)
			}
			provider := storeTestProvider{name: "kraken", fetch: func(context.Context, []Asset) ([]Observation, error) {
				traded := databaseNow.Add(-time.Second)
				observation := rateObservation("kraken", "65000")
				observation.SourceUpdatedAt = &traded
				observation.ReceivedAt = observation.ReceivedAt.Add(-3 * time.Second)
				return []Observation{observation}, nil
			}}
			if err := store.Collect(ctx, []Provider{provider}, DefaultPolicy()); err != nil {
				t.Fatalf("a fresh trade received on a host an hour off the database was refused: %v", err)
			}
			rows, err := store.List(ctx, []string{"btc"}, DefaultPolicy())
			if err != nil || len(rows) != 1 || rows[0].Price == nil || rows[0].Price.String() != "65000" {
				t.Fatalf("the fresh trade is not a rate: %#v, %v", rows, err)
			}
			var age time.Duration
			var seconds float64
			if err := db.Raw(`SELECT extract(epoch FROM clock_timestamp() - received_at)
				FROM market_rate_observations WHERE provider = 'kraken'`).Scan(&seconds).Error; err != nil {
				t.Fatal(err)
			}
			if age = time.Duration(seconds * float64(time.Second)); age < 3*time.Second || age > 30*time.Second {
				t.Fatalf("a receipt 3s old is stored %s before the database's clock", age)
			}
		})
	}
}

func TestStoreDisposableObservationsDoNotPreventCoinDeletion(t *testing.T) {
	store, owner, coinID := rateStoreFixture(t)
	ctx := context.Background()
	claim, claimed, err := store.claim(ctx, "kraken")
	if err != nil || !claimed {
		t.Fatalf("claim: %v, %v", claimed, err)
	}
	if err := store.finish(ctx, claim, []Observation{rateObservation("kraken", "65000")}, nil, DefaultPolicy()); err != nil {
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
	if err := store.finish(ctx, claim, []Observation{rateObservation("kraken", price)}, nil, DefaultPolicy()); err != nil {
		t.Fatal(err)
	}
	rateExec(t, owner, `INSERT INTO coins (id, code, name, symbol)
		VALUES (?, 'trx', 'Tron', 'TRX')`, uuid.New())
	rows, err := store.List(ctx, []string{"trx", "btc"}, DefaultPolicy())
	if err != nil || len(rows) != 2 {
		t.Fatalf("list: %#v, %v", rows, err)
	}
	btc, trx := rows[0], rows[1]
	if btc.CoinCode != "btc" || btc.Price == nil || btc.Price.String() != price || len(btc.Sources) != 1 {
		t.Fatalf("exact BTC price did not survive PostgreSQL: %#v", btc)
	}
	if trx.CoinCode != "trx" || trx.Price != nil || trx.Status != "unavailable" {
		t.Fatalf("missing rate presented as available: %#v", trx)
	}
	if _, err := store.List(ctx, []string{"not-registered"}, DefaultPolicy()); !errors.Is(err, ErrUnknownCoin) {
		t.Fatalf("unregistered coin was accepted: %v", err)
	}
	rateExec(t, owner, `UPDATE market_rate_observations
		SET source_updated_at = clock_timestamp() - interval '10 minutes',
		    received_at = clock_timestamp() WHERE coin_id = ?`, coinID)
	rows, err = store.List(ctx, []string{"btc"}, DefaultPolicy())
	if err != nil || len(rows) != 1 || rows[0].Price != nil || rows[0].Status != "stale" {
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
	if err := store.finish(ctx, old, []Observation{rateObservation("kraken", "1")}, nil, DefaultPolicy()); !errors.Is(err, errPollLeaseLost) {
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
	if err := store.finish(ctx, old, []Observation{rateObservation("kraken", "1")}, nil, DefaultPolicy()); !errors.Is(err, errPollLeaseLost) {
		t.Fatalf("expired worker can publish: %v", err)
	}
	if err := store.finish(ctx, current, []Observation{rateObservation("kraken", "65000")}, nil, DefaultPolicy()); err != nil {
		t.Fatal(err)
	}
	if err := store.finish(ctx, old, nil, &ProviderError{Code: "timeout"}, DefaultPolicy()); !errors.Is(err, errPollLeaseLost) {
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
	if err := store.finish(ctx, initial, []Observation{observation}, nil, DefaultPolicy()); err != nil {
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
		if err := store.finish(ctx, claim, []Observation{observation}, nil, DefaultPolicy()); err != nil {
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
	for provider, minimum := range map[string]float64{"kraken": 24, "bitfinex": 24, "bitstamp": 24, "gemini": 24, "btse": 24} {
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
		if err := store.finish(ctx, claim, nil, &ProviderError{Code: "rate_limited", RetryAfter: 15 * time.Minute}, DefaultPolicy()); !errors.As(err, &providerErr) || providerErr.Code != "rate_limited" {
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
	if err := store.finish(ctx, claim, []Observation{rateObservation("kraken", "65000")}, nil, DefaultPolicy()); err != nil {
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
	for provider, limit := range map[string]int{"kraken": 8, "bitfinex": 7, "btse": 8} {
		t.Run(provider, func(t *testing.T) {
			store, owner, _ := rateStoreFixture(t)
			for i := range limit + 3 {
				instrument := fmt.Sprintf("TST%02dUSD", i)
				switch provider {
				case "bitfinex":
					instrument = "t" + instrument
				case "btse":
					instrument = fmt.Sprintf("TST%02d-USD", i)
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
				replica, err := NewStore(store.db)
				if err != nil {
					t.Fatal(err)
				}
				var providerErr *ProviderError
				if err := replica.Collect(context.Background(), []Provider{source}, DefaultPolicy()); !errors.As(err, &providerErr) || selectionErr != nil {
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
	outcomes := make(chan error, replicas)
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
			outcomes <- replica.Collect(context.Background(), []Provider{provider}, DefaultPolicy())
		}()
	}
	close(start)
	workers.Wait()
	close(outcomes)
	// The one that polled finishes clean; every other replica records a heartbeat, neither a clean cycle nor a failure.
	clean := 0
	for err := range outcomes {
		switch {
		case err == nil:
			clean++
		case !errors.Is(err, tasks.ErrContended):
			t.Fatal(err)
		}
	}
	if clean != 1 {
		t.Fatalf("%d replicas polled cleanly, want the one that held the claim", clean)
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
	if err := store.Collect(ctx, []Provider{provider}, DefaultPolicy()); !errors.As(err, &providerErr) {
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
	if err := store.Collect(ctx, []Provider{provider}, DefaultPolicy()); err == nil {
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
	if err := store.Collect(ctx, []Provider{provider}, DefaultPolicy()); !errors.As(err, &providerErr) || providerErr.Code != "invalid_response" {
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

func rateSuspensionFixture(t *testing.T) (*Store, *gorm.DB, uuid.UUID) {
	t.Helper()
	owner := testutil.NewPostgresDB(t)
	coinID := uuid.New()
	rateExec(t, owner, `INSERT INTO coins (id, code, name, symbol, meta)
		VALUES (?, 'btc', 'Bitcoin', 'BTC',
		'{"rate_sources":{"kraken":"XXBTZUSD","bitfinex":"tBTCUSD","bitstamp":"btcusd"}}')`, coinID)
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

func ratePricedProviders(prices map[string]string) []Provider {
	instruments := map[string]string{"kraken": "XXBTZUSD", "bitfinex": "tBTCUSD", "bitstamp": "btcusd"}
	providers := make([]Provider, 0, len(prices))
	for name, price := range prices {
		providers = append(providers, storeTestProvider{name: name,
			fetch: func(_ context.Context, _ []Asset) ([]Observation, error) {
				now := time.Now().UTC()
				stamp := now.Add(-time.Second)
				return []Observation{{CoinCode: "btc", Provider: name, Instrument: instruments[name],
					QuoteCurrency: "USD", Price: decimal.RequireFromString(price),
					SourceUpdatedAt: &stamp, ReceivedAt: now}}, nil
			}})
	}
	return providers
}

func rateSourceState(t *testing.T, states []SourceState, provider string) SourceState {
	t.Helper()
	for _, state := range states {
		if state.Provider == provider {
			return state
		}
	}
	t.Fatalf("no source state for %s in %+v", provider, states)
	return SourceState{}
}

func TestCollectorSuspendsTheDisagreeingSourceAndAnOperatorRestoresIt(t *testing.T) {
	store, owner, _ := rateSuspensionFixture(t)
	ctx := context.Background()

	if err := store.Collect(ctx, ratePricedProviders(map[string]string{
		"kraken": "2.90", "bitfinex": "2.93", "bitstamp": "2.88"}), DefaultPolicy()); err != nil {
		t.Fatal(err)
	}
	states, err := store.SourceStates(ctx)
	if err != nil || len(states) != 3 {
		t.Fatalf("source states = %+v, %v", states, err)
	}
	for _, state := range states {
		if !state.Enabled || state.Reason != "" || state.ObservedPrice != nil || state.ChangedAt != nil {
			t.Fatalf("an agreeing poll wrote a suspension: %+v", state)
		}
	}

	// Poll separately: one batch would leave which prices each evaluation sees to commit order.
	for _, provider := range []string{"kraken", "bitstamp"} {
		ratePollDue(t, owner, provider)
	}
	if err := store.Collect(ctx, ratePricedProviders(map[string]string{
		"kraken": "2.92", "bitstamp": "2.91"}), DefaultPolicy()); err != nil {
		t.Fatal(err)
	}
	ratePollDue(t, owner, "bitfinex")
	if err := store.Collect(ctx, ratePricedProviders(map[string]string{
		"bitfinex": "4.95"}), DefaultPolicy()); err != nil {
		t.Fatal(err)
	}
	states, err = store.SourceStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	suspended := rateSourceState(t, states, "bitfinex")
	if suspended.Enabled || suspended.Reason != ReasonOutlier || suspended.ChangedBy != "collector" ||
		suspended.ObservedPrice == nil || suspended.ObservedPrice.String() != "4.95" ||
		suspended.PeerMedian == nil || suspended.PeerMedian.String() != "2.92" ||
		suspended.DeviationBPS == nil || *suspended.DeviationBPS != 6952 ||
		suspended.PeerCount == nil || *suspended.PeerCount != 3 || suspended.ChangedAt == nil {
		t.Fatalf("bitfinex suspension = %+v", suspended)
	}
	for _, provider := range []string{"kraken", "bitstamp"} {
		if state := rateSourceState(t, states, provider); !state.Enabled || state.ChangedAt != nil {
			t.Fatalf("%s was disturbed by its neighbour's error: %+v", provider, state)
		}
	}

	// A plausible price, so only the suspension keeps it out (2.915 from two, not 2.92 from three).
	ratePollDue(t, owner, "bitfinex")
	if err := store.Collect(ctx, ratePricedProviders(map[string]string{
		"bitfinex": "2.93"}), DefaultPolicy()); err != nil {
		t.Fatal(err)
	}
	rows, err := store.List(ctx, []string{"btc"}, DefaultPolicy())
	if err != nil || len(rows) != 1 {
		t.Fatalf("list = %+v, %v", rows, err)
	}
	rate := rows[0]
	if rate.Status != "fresh" || rate.Price == nil || rate.Price.String() != "2.915" ||
		len(rate.Sources) != 2 || slices.Contains(rate.Sources, "bitfinex") {
		t.Fatalf("the suspended source still moved the rate: %+v", rate)
	}
	stored := false
	for _, observation := range rate.Observations {
		if observation.Provider == "bitfinex" {
			stored = observation.Disabled && observation.Price.String() == "2.93"
		}
	}
	if len(rate.Observations) != 3 || !stored {
		t.Fatalf("the suspended source's current price is hidden from the operator: %+v", rate.Observations)
	}
	if held := rateSourceState(t, mustSourceStates(t, store), "bitfinex"); held.Enabled ||
		held.ObservedPrice == nil || held.ObservedPrice.String() != "4.95" {
		t.Fatalf("a suspended source reinstated itself by polling: %+v", held)
	}

	restored, err := store.SetSourceState(ctx, "btc", "bitfinex", true, "operator review", "operator:console")
	if err != nil {
		t.Fatal(err)
	}
	if !restored.Enabled || restored.Reason != "operator review" || restored.ChangedBy != "operator:console" ||
		restored.ObservedPrice != nil || restored.PeerMedian != nil || restored.DeviationBPS != nil ||
		restored.ChangedAt == nil {
		t.Fatalf("restoring left the evidence behind: %+v", restored)
	}
	states, err = store.SourceStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stored := rateSourceState(t, states, "bitfinex"); !stored.Enabled ||
		stored.PeerCount != nil || stored.ObservedPrice != nil || stored.DeviationBPS != nil {
		t.Fatalf("stored state after restoring = %+v", stored)
	}

	rows, err = store.List(ctx, []string{"btc"}, DefaultPolicy())
	if err != nil || len(rows) != 1 {
		t.Fatalf("list after restoring = %+v, %v", rows, err)
	}
	if len(rows[0].Sources) != 3 || rows[0].Price == nil || rows[0].Price.String() != "2.92" ||
		!slices.Contains(rows[0].Sources, "bitfinex") {
		t.Fatalf("a restored source does not contribute: %+v", rows[0])
	}
}

func mustSourceStates(t *testing.T, store *Store) []SourceState {
	t.Helper()
	states, err := store.SourceStates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return states
}

func TestSetSourceStateNamesUnknownCoinsAndUnmappedProviders(t *testing.T) {
	store, _, _ := rateSuspensionFixture(t)
	ctx := context.Background()
	for name, test := range map[string]struct {
		coin, provider string
		want           error
	}{
		"unknown coin":      {"doge", "kraken", ErrUnknownCoin},
		"invalid coin code": {"do ge", "kraken", ErrUnknownCoin},
		"unmapped provider": {"btc", "gemini", ErrUnmappedProvider},
		"unknown provider":  {"btc", "binance", ErrUnmappedProvider},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := store.SetSourceState(ctx, test.coin, test.provider, false, "manual", "operator:console"); !errors.Is(err, test.want) {
				t.Fatalf("error = %v, want %v", err, test.want)
			}
		})
	}
	// Positive control: a mapped pair writes, so the refusals above are not a broken statement.
	if _, err := store.SetSourceState(ctx, "btc", "kraken", false, "manual", "operator:console"); err != nil {
		t.Fatalf("a mapped pair was refused: %v", err)
	}
}

func TestSourceStateEvidenceIsFencedByTheDatabase(t *testing.T) {
	_, owner, coinID := rateSuspensionFixture(t)
	insert := `INSERT INTO market_rate_source_states (
			coin_id, provider, enabled, reason, peer_count,
			observed_price, peer_median, deviation_bps, changed_by, recovering_since
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	testutil.WithPostgresRole(t, owner, testutil.PostgresRuntimeRole, func(db *gorm.DB) {
		// Positive control: without it every refusal below could come from a typo.
		if err := db.Exec(insert, coinID, "bitstamp", false, "outlier",
			3, "4.95", "2.92", 6952, "collector", time.Now()).Error; err != nil {
			t.Fatalf("a well-formed suspension was refused: %v", err)
		}

		for name, test := range map[string]struct {
			args       []any
			constraint string
		}{
			"enabled with evidence": {
				[]any{coinID, "kraken", true, "restored", 3, "4.95", "2.92", 6952, "operator:console", nil},
				"market_rate_source_states_enabled_carries_no_evidence"},
			"half the evidence": {
				[]any{coinID, "kraken", false, "outlier", nil, "4.95", "2.92", 6952, "collector", nil},
				"market_rate_source_states_evidence_is_whole"},
			"disabled without a reason": {
				[]any{coinID, "kraken", false, nil, nil, nil, nil, nil, "collector", nil},
				"market_rate_source_states_disabled_states_a_reason"},
			"an unattributed change": {
				[]any{coinID, "kraken", true, "restored", nil, nil, nil, nil, "mallory", nil},
				"market_rate_source_states_changed_by_identity"},
			"a negative distance": {
				[]any{coinID, "kraken", false, "outlier", 3, "4.95", "2.92", -1, "collector", nil},
				"market_rate_source_states_deviation_is_a_distance"},
			"a free price": {
				[]any{coinID, "kraken", false, "outlier", 3, "0", "2.92", 6952, "collector", nil},
				"market_rate_source_states_observed_price_usable"},
			"a median of two": {
				[]any{coinID, "kraken", false, "outlier", 2, "4.95", "2.92", 6952, "collector", nil},
				"market_rate_source_states_peer_count_is_a_quorum"},
			"a person's suspension waiting to return": {
				[]any{coinID, "kraken", false, "under review", nil, nil, nil, nil, "operator:console", time.Now()},
				"market_rate_source_states_only_a_collector_outlier_returns"},
			"an enabled source waiting to return": {
				[]any{coinID, "kraken", true, "outlier", nil, nil, nil, nil, "collector", time.Now()},
				"market_rate_source_states_only_a_collector_outlier_returns"},
			"a retired venue": {
				[]any{coinID, "coinranking", true, "restored", nil, nil, nil, nil, "operator:console", nil},
				"market_rate_source_states_provider_check"},
			"an unimplemented venue": {
				[]any{coinID, "binance", true, "restored", nil, nil, nil, nil, "operator:console", nil},
				"market_rate_source_states_provider_check"},
		} {
			t.Run(name, func(t *testing.T) {
				err := db.Exec(insert, test.args...).Error
				var databaseError *pgconn.PgError
				if !errors.As(err, &databaseError) {
					t.Fatalf("error = %v, want a PostgreSQL refusal", err)
				}
				if databaseError.Code != "23514" || databaseError.ConstraintName != test.constraint {
					t.Fatalf("refused by %s (%s), want %s",
						databaseError.ConstraintName, databaseError.Code, test.constraint)
				}
			})
		}
		if err := db.Exec(`DELETE FROM market_rate_source_states`).Error; err == nil {
			t.Fatal("runtime can delete the record of a suspension")
		}
	})

	// The API is the only writer: fiatless_admin reads the record (the Prices page, migration 162) and changes nothing.
	testutil.WithPostgresRole(t, owner, testutil.PostgresAdminRole, func(db *gorm.DB) {
		var count int64
		if err := db.Table("market_rate_source_states").Count(&count).Error; err != nil || count != 1 {
			t.Fatalf("admin read of market_rate_source_states = %d, %v; want the one suspension", count, err)
		}
		for name, write := range map[string]func() error{
			"insert": func() error {
				return db.Exec(insert, coinID, "gemini", false, "outlier", 3, "4.95", "2.92", 6952, "collector", nil).Error
			},
			"update": func() error { return db.Exec(`UPDATE market_rate_source_states SET reason = 'restored'`).Error },
			"delete": func() error { return db.Exec(`DELETE FROM market_rate_source_states`).Error },
		} {
			var databaseError *pgconn.PgError
			if err := write(); !errors.As(err, &databaseError) || databaseError.Code != "42501" {
				t.Fatalf("admin %s of market_rate_source_states = %v, want 42501", name, err)
			}
		}
	})
}

func TestARestoredSourceSurvivesAnotherProvidersPoll(t *testing.T) {
	store, owner, _ := rateSuspensionFixture(t)
	ctx := context.Background()
	if err := store.Collect(ctx, ratePricedProviders(map[string]string{
		"kraken": "2.92", "bitstamp": "2.91"}), DefaultPolicy()); err != nil {
		t.Fatal(err)
	}
	if err := store.Collect(ctx, ratePricedProviders(map[string]string{
		"bitfinex": "4.95"}), DefaultPolicy()); err != nil {
		t.Fatal(err)
	}
	states, err := store.SourceStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rateSourceState(t, states, "bitfinex").Enabled {
		t.Fatal("the outlier was never suspended, so restoring it proves nothing")
	}
	if _, err := store.SetSourceState(ctx, "btc", "bitfinex", true, "operator review", "operator:console"); err != nil {
		t.Fatal(err)
	}

	ratePollDue(t, owner, "kraken")
	if err := store.Collect(ctx, ratePricedProviders(map[string]string{
		"kraken": "2.93"}), DefaultPolicy()); err != nil {
		t.Fatal(err)
	}
	states, err = store.SourceStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	restored := rateSourceState(t, states, "bitfinex")
	if !restored.Enabled || restored.ChangedBy != "operator:console" {
		t.Fatalf("another provider's poll undid the operator's restore: %+v", restored)
	}
	rows, err := store.List(ctx, []string{"btc"}, DefaultPolicy())
	if err != nil || len(rows) != 1 {
		t.Fatalf("list = %+v, %v", rows, err)
	}
	for _, observation := range rows[0].Observations {
		if observation.Provider == "bitfinex" && observation.Disabled {
			t.Fatal("the read path still treats the restored source as suspended")
		}
	}
	if rows[0].Status != "fresh" || rows[0].Price == nil || rows[0].Price.String() != "2.92" ||
		slices.Contains(rows[0].Sources, "bitfinex") {
		t.Fatalf("restored-but-stale source moved the rate: %+v", rows[0])
	}
}

// Two guards hold this jointly (no re-evaluation, enabled-only upsert); it fails only when both are gone.
func TestAManualSuspensionIsNeverOverwrittenByTheCollector(t *testing.T) {
	store, _, _ := rateSuspensionFixture(t)
	ctx := context.Background()
	if err := store.Collect(ctx, ratePricedProviders(map[string]string{
		"kraken": "2.92", "bitstamp": "2.91"}), DefaultPolicy()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetSourceState(ctx, "btc", "bitfinex", false, "under review", "operator:console"); err != nil {
		t.Fatal(err)
	}
	if err := store.Collect(ctx, ratePricedProviders(map[string]string{
		"bitfinex": "4.95"}), DefaultPolicy()); err != nil {
		t.Fatal(err)
	}
	states, err := store.SourceStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	manual := rateSourceState(t, states, "bitfinex")
	if manual.Enabled || manual.Reason != "under review" || manual.ChangedBy != "operator:console" ||
		manual.ObservedPrice != nil || manual.PeerCount != nil {
		t.Fatalf("the collector overwrote an operator's suspension: %+v", manual)
	}
}

// RATES-FLICKER: a suspended source used to stay out for good, so sources only ever decreased. It returns once its
// price has stayed within half the band of its peers for the cooldown, and the return is audited.
func TestAnOutlierReturnsAfterItsCooldownWithAnAuditRow(t *testing.T) {
	store, owner, coinID := rateSuspensionFixture(t)
	ctx := context.Background()
	if err := store.Collect(ctx, ratePricedProviders(map[string]string{
		"kraken": "2.92", "bitstamp": "2.91"}), DefaultPolicy()); err != nil {
		t.Fatal(err)
	}
	if err := store.Collect(ctx, ratePricedProviders(map[string]string{"bitfinex": "4.95"}), DefaultPolicy()); err != nil {
		t.Fatal(err)
	}
	if rateSourceState(t, mustSourceStates(t, store), "bitfinex").Enabled {
		t.Fatal("the outlier was never suspended, so its return proves nothing")
	}
	waiting := func() *time.Time {
		t.Helper()
		var since *time.Time
		if err := owner.Raw(`SELECT recovering_since FROM market_rate_source_states WHERE coin_id = ? AND provider = 'bitfinex'`,
			coinID).Row().Scan(&since); err != nil {
			t.Fatal(err)
		}
		return since
	}
	poll := func(price string) {
		t.Helper()
		ratePollDue(t, owner, "bitfinex")
		if err := store.Collect(ctx, ratePricedProviders(map[string]string{"bitfinex": price}), DefaultPolicy()); err != nil {
			t.Fatal(err)
		}
	}
	// Peers make 2.915. 2.93 is 51 bps off, inside half the 200 bps band: the wait starts, the source stays out.
	poll("2.93")
	if since := waiting(); since == nil || rateSourceState(t, mustSourceStates(t, store), "bitfinex").Enabled {
		t.Fatalf("a near price: waiting since %v; the source returned before its cooldown", since)
	}
	// 2.96 is 154 bps off: inside the band that suspends, outside the one that returns. The wait starts over.
	poll("2.96")
	if since := waiting(); since != nil {
		t.Fatalf("a price outside half the band kept the wait from %v", since)
	}
	poll("2.92")
	if waiting() == nil {
		t.Fatal("a near price again did not start a new wait")
	}
	rateExec(t, owner, `UPDATE market_rate_source_states
		SET recovering_since = recovering_since - make_interval(secs => ?) - interval '1 second'
		WHERE coin_id = ? AND provider = 'bitfinex'`, RecoveryCooldown.Seconds(), coinID)
	poll("2.925")
	returned := rateSourceState(t, mustSourceStates(t, store), "bitfinex")
	if !returned.Enabled || returned.Reason != ReasonRecovered || returned.ChangedBy != "collector" ||
		returned.ObservedPrice != nil || returned.PeerMedian != nil || returned.PeerCount != nil || waiting() != nil {
		t.Fatalf("after its cooldown near its peers the source is %+v", returned)
	}
	var audits []struct {
		ActorType, ActorID, TargetID string
		Before, After, Metadata      string
	}
	if err := owner.Raw(`SELECT actor_type, actor_id, target_id, before_state::text AS before,
		       after_state::text AS after, metadata::text AS metadata
		  FROM audit_events WHERE action = 'rate_source.recover'`).Scan(&audits).Error; err != nil {
		t.Fatal(err)
	}
	if len(audits) != 1 || audits[0].ActorType != "worker" || audits[0].ActorID != "collector" ||
		audits[0].TargetID != "btc:bitfinex" || audits[0].Before != `{"reason": "outlier", "enabled": false}` ||
		audits[0].After != `{"reason": "recovered", "enabled": true}` ||
		!strings.Contains(audits[0].Metadata, `"price": "2.925"`) || !strings.Contains(audits[0].Metadata, `"peer_median": "2.915"`) ||
		!strings.Contains(audits[0].Metadata, `"suspended_price": "4.95"`) {
		t.Fatalf("the return's audit rows = %+v", audits)
	}
	rows, err := store.List(ctx, []string{"btc"}, DefaultPolicy())
	if err != nil || len(rows) != 1 || !slices.Contains(rows[0].Sources, "bitfinex") {
		t.Fatalf("the returned source does not count: %+v, %v", rows, err)
	}
	// Back from the collector, a fresh deviation suspends it again: the return is no exemption.
	poll("4.96")
	if again := rateSourceState(t, mustSourceStates(t, store), "bitfinex"); again.Enabled || again.Reason != ReasonOutlier {
		t.Fatalf("a returned source that strays again is %+v", again)
	}
}

// A person's suspension is theirs: near its peers for any time, it never returns by itself.
func TestAPersonsSuspensionNeverReturnsByItself(t *testing.T) {
	store, owner, coinID := rateSuspensionFixture(t)
	ctx := context.Background()
	if err := store.Collect(ctx, ratePricedProviders(map[string]string{
		"kraken": "2.92", "bitstamp": "2.91"}), DefaultPolicy()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetSourceState(ctx, "btc", "bitfinex", false, "outlier", "operator:console"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		ratePollDue(t, owner, "bitfinex")
		if err := store.Collect(ctx, ratePricedProviders(map[string]string{"bitfinex": "2.915"}), DefaultPolicy()); err != nil {
			t.Fatal(err)
		}
		rateExec(t, owner, `UPDATE market_rate_source_states SET changed_at = changed_at - interval '1 day'
			WHERE coin_id = ? AND provider = 'bitfinex'`, coinID)
	}
	if held := rateSourceState(t, mustSourceStates(t, store), "bitfinex"); held.Enabled || held.ChangedBy != "operator:console" {
		t.Fatalf("an operator's suspension returned by itself: %+v", held)
	}
}

// A network this install runs, provisioned with its native asset of a coin of this code and mapping.
func quotedNetwork(t *testing.T, db *gorm.DB, code, sources string, reference int) uuid.UUID {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	rateExec(t, db, `INSERT INTO coins (id, code, name, symbol, is_active, meta) VALUES (?, ?, ?, ?, false, ?::jsonb)`,
		coinID, code, code+" coin", strings.ToUpper(code), `{"rate_sources":`+sources+`}`)
	rateExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active) VALUES (?, ?, ?, ?, ?, true)`,
		chainID, "chain-"+blockchainID.String()[:8], code+" chain", strings.ToUpper(code), coinID)
	rateExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, ?, ?, 'TESTNET')`,
		blockchainID, chainID, code+" network", strings.ToUpper(code))
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: fmt.Sprintf("%08x", reference),
		NativeDecimals: 6, RequiredConfirmations: 2, ProvisioningReason: "rates quoted test", VerificationSource: "test",
	}}, "rates-quoted-test"); err != nil {
		t.Fatalf("provision %s: %v", code, err)
	}
	return blockchainID
}

// REFERENCE-25: the API lists a coin only with an asset on a network this install runs, and takes its code in any case.
func TestQuotedListsOnlyTheCoinsOfRunningNetworksInAnyCase(t *testing.T) {
	owner := testutil.NewPostgresDB(t)
	running := quotedNetwork(t, owner, "qrun", `{"kraken":"QRUNUSD"}`, 0x51)
	quotedNetwork(t, owner, "qoff", `{"kraken":"QOFFUSD"}`, 0x52)
	rateExec(t, owner, `INSERT INTO coins (id, code, name, symbol, meta) VALUES (?, 'qnone', 'No asset', 'QNONE',
		'{"rate_sources":{"kraken":"QNONEUSD"}}')`, uuid.New())
	store, err := NewStore(owner, running)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	codes := func(rates []Rate) []string {
		var listed []string
		for _, rate := range rates {
			listed = append(listed, rate.CoinCode)
		}
		return listed
	}
	// is_active is false on every coin here: quoting follows the mapping and the network, never the flag.
	for name, asked := range map[string][]string{"every": nil, "lower": {"qrun"}, "upper": {"QRUN"}, "mixed": {"qRuN"}} {
		listed, err := store.Quoted(ctx, asked, DefaultPolicy())
		if err != nil || !slices.Equal(codes(listed), []string{"qrun"}) {
			t.Fatalf("%s: listed %v, %v; want the running network's coin by its stored code", name, codes(listed), err)
		}
	}
	for _, asked := range [][]string{{"qoff"}, {"qnone"}, {"qrun", "qoff"}, {"nope"}} {
		if listed, err := store.Quoted(ctx, asked, DefaultPolicy()); !errors.Is(err, ErrUnknownCoin) {
			t.Fatalf("%v: listed %v, %v; want ErrUnknownCoin", asked, codes(listed), err)
		}
	}
	idle, err := NewStore(owner)
	if err != nil {
		t.Fatal(err)
	}
	if listed, err := idle.Quoted(ctx, nil, DefaultPolicy()); err != nil || len(listed) != 0 {
		t.Fatalf("an install running no network quotes %v, %v", codes(listed), err)
	}
}

// A provider's task asks every tick; a tick with nothing due must not read as a clean cycle, or a provider failing every
// poll would look healthy between polls and LaneFailingEveryCycle would never see it.
func TestATickWithNothingDueIsAHeartbeatNotACleanCycle(t *testing.T) {
	store, _, _ := rateStoreFixture(t)
	ctx := context.Background()
	failing := storeTestProvider{name: "kraken", fetch: func(context.Context, []Asset) ([]Observation, error) {
		return nil, &ProviderError{Code: "unavailable"}
	}}
	var providerErr *ProviderError
	if err := store.Collect(ctx, []Provider{failing}, DefaultPolicy()); !errors.As(err, &providerErr) {
		t.Fatalf("a failed poll = %v, want its provider error", err)
	}
	if err := store.Collect(ctx, []Provider{failing}, DefaultPolicy()); !errors.Is(err, tasks.ErrContended) {
		t.Fatalf("a tick before the provider is due again = %v, want a heartbeat", err)
	}
}
