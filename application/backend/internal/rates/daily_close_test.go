package rates

import (
	"context"
	"strings"
	"testing"
	"time"

	appdb "github.com/devforth/fiatless/application/backend/internal/db"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/shopspring/decimal"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// The runtime's store on a session 14 hours ahead of UTC: a close dated by the session's zone lands on the wrong day.
func closeStoreFixture(t *testing.T) (*Store, *gorm.DB) {
	t.Helper()
	_, owner, _ := rateStoreFixture(t)
	dsn := strings.Replace(testutil.PostgresRoleDSN(t, owner, testutil.PostgresRuntimeRole),
		"TimeZone=UTC", "TimeZone=Pacific/Kiritimati", 1)
	runtime, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: appdb.Logger().LogMode(gormlogger.Error)})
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
	return store, owner
}

// One poll of provider that reports price for BTC, traded a second ago.
func pollPrice(t *testing.T, store *Store, owner *gorm.DB, provider, instrument, price string) {
	t.Helper()
	ratePollDue(t, owner, provider)
	fetch := func(_ context.Context, assets []Asset) ([]Observation, error) {
		now := time.Now().UTC()
		traded := now.Add(-time.Second)
		return []Observation{{CoinCode: assets[0].CoinCode, Provider: provider, Instrument: instrument,
			Price: decimal.RequireFromString(price), SourceUpdatedAt: &traded, ReceivedAt: now}}, nil
	}
	if err := store.Collect(context.Background(), []Provider{storeTestProvider{name: provider, fetch: fetch}},
		DefaultPolicy()); err != nil {
		t.Fatal(err)
	}
}

// "day price" for each close, oldest first.
func closes(t *testing.T, owner *gorm.DB) []string {
	t.Helper()
	var rows []string
	if err := owner.Raw(`SELECT day::text || ' ' || trim_scale(price)::text FROM market_rate_daily ORDER BY day`).
		Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

func today(t *testing.T, owner *gorm.DB) string {
	t.Helper()
	var day string
	if err := owner.Raw(`SELECT (clock_timestamp() AT TIME ZONE 'UTC')::date::text`).Scan(&day).Error; err != nil {
		t.Fatal(err)
	}
	return day
}

func keepCloses(t *testing.T, store *Store) []Rate {
	t.Helper()
	fresh, err := store.KeepDailyCloses(context.Background(), DefaultPolicy())
	if err != nil {
		t.Fatal(err)
	}
	return fresh
}

// A coin's day keeps one close, its last fresh aggregate: one source alone, or two that disagree, write nothing and
// leave the day's close as it was; another day's close stays.
func TestTheDailyCloseIsTheDaysLastFreshAggregate(t *testing.T) {
	store, owner := closeStoreFixture(t)

	pollPrice(t, store, owner, "kraken", "XXBTZUSD", "65000")
	if fresh := keepCloses(t, store); len(fresh) != 0 {
		t.Fatalf("one source alone wrote %+v, want no close", fresh)
	}
	if got := closes(t, owner); len(got) != 0 {
		t.Fatalf("closes after one source alone = %v, want none", got)
	}

	pollPrice(t, store, owner, "bitfinex", "tBTCUSD", "65000")
	day := today(t, owner)
	rateExec(t, owner, `INSERT INTO market_rate_daily (coin_id, day, price, observed_at)
		SELECT id, ?::date - 1, 60000, (?::date - 1)::timestamp AT TIME ZONE 'UTC' + interval '23 hours'
		  FROM coins WHERE code = 'btc'`, day, day)
	if fresh := keepCloses(t, store); len(fresh) != 1 || fresh[0].CoinCode != "btc" {
		t.Fatalf("two agreeing sources wrote %+v, want BTC's close", fresh)
	}
	yesterday := closes(t, owner)[0]
	if got := closes(t, owner); len(got) != 2 || got[1] != day+" 65000" {
		t.Fatalf("closes = %v, want yesterday's and %s 65000", got, day)
	}

	pollPrice(t, store, owner, "kraken", "XXBTZUSD", "66000")
	pollPrice(t, store, owner, "bitfinex", "tBTCUSD", "66000")
	keepCloses(t, store)
	if got := closes(t, owner); len(got) != 2 || got[0] != yesterday || got[1] != day+" 66000" {
		t.Fatalf("closes after a later fresh rate = %v, want %s and %s 66000", got, yesterday, day)
	}

	pollPrice(t, store, owner, "bitfinex", "tBTCUSD", "90000")
	if fresh := keepCloses(t, store); len(fresh) != 0 {
		t.Fatalf("two disagreeing sources wrote %+v, want no close", fresh)
	}
	if got := closes(t, owner); got[1] != day+" 66000" {
		t.Fatalf("closes after a dispute = %v, want the day's last fresh close kept", got)
	}
}

// A write is ordered by when its rate was observed, not by when it commits: an older observation never replaces a
// newer close.
func TestAnOlderObservationNeverReplacesTheDaysClose(t *testing.T) {
	store, owner := closeStoreFixture(t)
	pollPrice(t, store, owner, "kraken", "XXBTZUSD", "65000")
	pollPrice(t, store, owner, "bitfinex", "tBTCUSD", "65000")
	keepCloses(t, store)
	// Later in the same day than any write this test makes.
	rateExec(t, owner, `UPDATE market_rate_daily SET price = 70000,
		observed_at = (day + 1)::timestamp AT TIME ZONE 'UTC' - interval '1 microsecond'`)
	keepCloses(t, store)
	if got := closes(t, owner); len(got) != 1 || !strings.HasSuffix(got[0], " 70000") {
		t.Fatalf("closes = %v, want the newer close kept", got)
	}
}
