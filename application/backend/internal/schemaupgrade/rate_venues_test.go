package schemaupgrade

import (
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"fiatless/internal/constants"
	"fiatless/internal/testutil"
)

const rateVenuesSlug = "_five_keyless_price_venues_and_outliers_that_return."

// An upgraded install: Coinranking's rows and mappings go, a seeded coin an operator left mapped gains its BTSE pair,
// an emptied mapping stays empty, and a standing suspension keeps its peer count, read from the sentence it had.
func TestTheRateVenueRepairRetiresCoinrankingAndKeepsTheEvidence(t *testing.T) {
	matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*"+rateVenuesSlug+"up.sql"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the rate venue migration: %v %v", matches, err)
	}
	name := filepath.Base(matches[0])
	version, err := strconv.ParseUint(strings.SplitN(name, "_", 2)[0], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	db := testutil.NewPostgresDB(t)
	if err := db.Transaction(func(tx *gorm.DB) error {
		return tx.Exec(testutil.ConcatenatedDownMigrationsFrom(t, version)).Error
	}); err != nil {
		t.Fatalf("roll back to version %d: %v", version-1, err)
	}
	btc, eth, custom := constants.DeriveCoinID("btc"), constants.DeriveCoinID("eth"), uuid.New()
	mustExec(t, db, `INSERT INTO coins (id, code, name, symbol, meta) VALUES
		(?, 'btc', 'Bitcoin', 'BTC', '{"operator":"kept","rate_sources":{"kraken":"XXBTZUSD","bitstamp":"btcusd","coinranking":"Qwsogvtv82FCd"}}'),
		(?, 'eth', 'Ethereum', 'ETH', '{"rate_sources":{}}'),
		(?, 'odd', 'Operator coin', 'ODD', '{"rate_sources":{"coinranking":"oddRankingId"}}')`, btc, eth, custom)
	for _, provider := range []string{"kraken", "coinranking"} {
		mustExec(t, db, `INSERT INTO market_rate_provider_polls (provider, fence, next_poll_at, last_attempt_at)
			VALUES (?, 1, now(), now())`, provider)
	}
	// The quote currency a later version drops, by default: the INSERT audit reads today's schema.
	mustExec(t, db, `ALTER TABLE market_rate_observations ALTER COLUMN quote_currency SET DEFAULT 'USD'`)
	mustExec(t, db, `INSERT INTO market_rate_observations
		(coin_id, provider, instrument, price, source_updated_at, received_at) VALUES
		(?, 'kraken', 'XXBTZUSD', 60712.8, now(), now()),
		(?, 'coinranking', 'Qwsogvtv82FCd', 60690.1, NULL, now())`, btc, btc)
	mustExec(t, db, `INSERT INTO market_rate_source_states
		(coin_id, provider, enabled, reason, observed_price, peer_median, deviation_bps, changed_by) VALUES
		(?, 'kraken', false, 'outlier', 63210, 60712.8, 412, 'collector'),
		(?, 'coinranking', false, 'no key', NULL, NULL, NULL, 'operator:console')`, btc, btc)
	// The sentence version 14 wrote, in the column the repair drops (an UPDATE: the INSERT audit reads today's schema).
	mustExec(t, db, `UPDATE market_rate_source_states SET detail = 'price deviated 412 bps from the 4-source median'
		WHERE coin_id = ? AND provider = 'kraken'`, btc)

	mustExec(t, db, migrationText(t, name))

	var left int64
	if err := db.Raw(`SELECT (SELECT count(*) FROM market_rate_provider_polls WHERE provider = 'coinranking')
		+ (SELECT count(*) FROM market_rate_observations WHERE provider = 'coinranking')
		+ (SELECT count(*) FROM market_rate_source_states WHERE provider = 'coinranking')
		+ (SELECT count(*) FROM coins WHERE meta->'rate_sources' ? 'coinranking')`).Scan(&left).Error; err != nil || left != 0 {
		t.Fatalf("Coinranking left %d rows or mappings behind: %v", left, err)
	}
	meta := func(id uuid.UUID) string {
		var text string
		if err := db.Raw(`SELECT meta::text FROM coins WHERE id = ?`, id).Scan(&text).Error; err != nil {
			t.Fatal(err)
		}
		return text
	}
	for id, want := range map[uuid.UUID]string{
		btc:    `{"operator": "kept", "rate_sources": {"btse": "BTC-USD", "kraken": "XXBTZUSD", "bitstamp": "btcusd"}}`,
		eth:    `{"rate_sources": {}}`,
		custom: `{"rate_sources": {}}`,
	} {
		if got := meta(id); got != want {
			t.Errorf("coin %s meta = %s\nwant %s", id, got, want)
		}
	}
	var peers *int
	if err := db.Raw(`SELECT peer_count FROM market_rate_source_states WHERE coin_id = ? AND provider = 'kraken'`, btc).
		Scan(&peers).Error; err != nil || peers == nil || *peers != 4 {
		t.Fatalf("the standing suspension's peer count = %v, %v; want the 4 its sentence named", peers, err)
	}
	var databaseError *pgconn.PgError
	err = db.Exec(`INSERT INTO market_rate_provider_polls (provider, fence, next_poll_at, last_attempt_at)
		VALUES ('coinranking', 1, now(), now())`).Error
	if !errors.As(err, &databaseError) || databaseError.ConstraintName != "market_rate_provider_polls_provider_check" {
		t.Fatalf("a Coinranking poll after the repair = %v", err)
	}
	mustExec(t, db, `INSERT INTO market_rate_provider_polls (provider, fence, next_poll_at, last_attempt_at)
		VALUES ('btse', 1, now(), now())`)
}
