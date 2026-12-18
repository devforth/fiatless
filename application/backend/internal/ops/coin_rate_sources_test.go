package ops

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/rates"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Records what each poll asked, and answers each with a trade.
type askedProvider struct {
	mu    sync.Mutex
	asked [][]string
}

func (p *askedProvider) Name() string { return "kraken" }

func (p *askedProvider) Fetch(_ context.Context, assets []rates.Asset) ([]rates.Observation, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	poll := make([]string, 0, len(assets))
	observations := make([]rates.Observation, 0, len(assets))
	now := time.Now().UTC()
	for _, asset := range assets {
		poll = append(poll, asset.CoinCode+":"+asset.Instrument)
		observations = append(observations, rates.Observation{
			CoinCode: asset.CoinCode, Provider: "kraken", Instrument: asset.Instrument,
			Price: decimal.NewFromInt(65000), ReceivedAt: now, SourceUpdatedAt: &now,
		})
	}
	p.asked = append(p.asked, poll)
	return observations, nil
}

func pricedCoin(t *testing.T, db *gorm.DB, code, meta string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol, rate_sources, logo_url)
		VALUES (?, ?, 'Coin', upper(?), ?::jsonb, '/static/x.svg')`, id, code, code, meta)
	return id
}

// The console's row for these sources on coin, written as the console writes it, and the door naming it.
func sourcesDoor(t *testing.T, db *gorm.DB, coin uuid.UUID, sources map[string]string, reason string) ConsoleDoor {
	t.Helper()
	return consoleDoor(t, db, coinRateSourcesConsoleAction, "coin", coin.String(),
		map[string]any{"rate_sources": sources, "reason": reason})
}

// The edit as the console sends it: its row written with db, the call made as run.
func setSources(t *testing.T, db, run *gorm.DB, coin uuid.UUID, sources map[string]string) (CoinRateSources, error) {
	t.Helper()
	return SetCoinRateSources(context.Background(), run, SetCoinRateSourcesRequest{
		CoinID: coin, RateSources: sources, ConsoleDoor: sourcesDoor(t, db, coin, sources, "the venue renamed its pair"),
	})
}

// The collector reads mappings at each poll: an edit reaches the next one with no restart.
func TestTheNextPollAsksTheEditedInstrument(t *testing.T) {
	db := testutilDB(t)
	coin := pricedCoin(t, db, "btc", `{"kraken":"XXBTZUSD"}`)
	provider := &askedProvider{}
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := rates.NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		poll := func() {
			t.Helper()
			testutil.MustExec(t, db, `UPDATE market_rate_provider_polls
				SET last_attempt_at = clock_timestamp() - interval '1 hour',
				    next_poll_at = clock_timestamp() - interval '1 second', lease_expires_at = NULL`)
			if err := store.Collect(context.Background(), []rates.Provider{provider}, rates.DefaultPolicy()); err != nil {
				t.Fatal(err)
			}
		}
		poll()
		if _, err := setSources(t, db, runtime, coin, map[string]string{"kraken": "XBTUSD", "bitstamp": "btcusd"}); err != nil {
			t.Fatal(err)
		}
		poll()
	})
	if len(provider.asked) != 2 || strings.Join(provider.asked[0], ",") != "btc:XXBTZUSD" ||
		strings.Join(provider.asked[1], ",") != "btc:XBTUSD" {
		t.Fatalf("the polls asked %q, want btc:XXBTZUSD then btc:XBTUSD", provider.asked)
	}
}

// Only rate_sources changes; the code and the audit row's before and after are what they were.
func TestSettingPriceSourcesReplacesTheMappingAndNothingElse(t *testing.T) {
	db := testutilDB(t)
	coin := pricedCoin(t, db, "eth", `{"kraken":"XETHZUSD","gemini":"ethusd"}`)
	set, err := setSources(t, db, db, coin, map[string]string{"kraken": "", "gemini": "ethusd", "btse": "ETH-USD"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"gemini": "ethusd", "btse": "ETH-USD"}
	if set.Code != "eth" || len(set.RateSources) != 2 || set.RateSources["gemini"] != "ethusd" ||
		set.RateSources["btse"] != "ETH-USD" || set.AuditEventID == uuid.Nil {
		t.Fatalf("set %+v, want %v with its audit event", set, want)
	}
	var stored struct {
		Code, Symbol, LogoURL string
		RateSources           string
	}
	if err := db.Raw(`SELECT code, symbol, logo_url, rate_sources::text AS rate_sources FROM coins WHERE id = ?`, coin).
		Scan(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Code != "eth" || stored.Symbol != "ETH" || stored.LogoURL != "/static/x.svg" ||
		stored.RateSources != `{"btse": "ETH-USD", "gemini": "ethusd"}` {
		t.Fatalf("the coin is %+v", stored)
	}
	var audit struct {
		ActorID, TargetID, Before, After, Reason string
	}
	if err := db.Raw(`SELECT actor_id, target_id, before_state::text AS before, after_state::text AS after,
		       metadata->>'reason' AS reason
		  FROM audit_events WHERE id = ? AND action = 'coin.rate_sources'
		   AND metadata->>'api_key' = 'operator:console' AND metadata ? 'console_audit_event_id'`,
		set.AuditEventID).Scan(&audit).Error; err != nil {
		t.Fatal(err)
	}
	if audit.ActorID != "owner@example.test" || audit.TargetID != "eth" || audit.Reason != "the venue renamed its pair" ||
		audit.Before != `{"rate_sources": {"gemini": "ethusd", "kraken": "XETHZUSD"}}` ||
		audit.After != `{"rate_sources": {"btse": "ETH-USD", "gemini": "ethusd"}}` {
		t.Fatalf("the audit row is %+v", audit)
	}

	// Every provider empty leaves the coin unquoted, and a mapping that was no object becomes one.
	bare := pricedCoin(t, db, "bare", `null`)
	if _, err := setSources(t, db, db, bare, map[string]string{"kraken": ""}); err != nil {
		t.Fatal(err)
	}
	var meta string
	if err := db.Raw(`SELECT rate_sources::text FROM coins WHERE id = ?`, bare).Scan(&meta).Error; err != nil {
		t.Fatal(err)
	}
	if meta != `{}` {
		t.Fatalf("bare rate_sources = %s", meta)
	}
}

func TestPriceSourcesTheCollectorCouldNotUseAreRefused(t *testing.T) {
	db := testutilDB(t)
	coin := pricedCoin(t, db, "trx", `{"kraken":"TRXUSD"}`)
	other := pricedCoin(t, db, "trx2", `{"bitstamp":"trxusd"}`)
	for _, tc := range []struct {
		name    string
		coin    uuid.UUID
		sources map[string]string
		reason  string
		want    error
		says    string
	}{
		{"unknown provider", coin, map[string]string{"binance": "TRXUSDT"}, "r", ErrInvalidRateSources,
			`unsupported rate provider "binance"`},
		{"retired provider", coin, map[string]string{"coinranking": "qUhEFk1I61atv"}, "r", ErrInvalidRateSources,
			`unsupported rate provider "coinranking"`},
		{"another venue's spelling", coin, map[string]string{"gemini": "TRXUSD"}, "r", ErrInvalidRateSources, "rate_sources.gemini: expected"},
		{"no mapping sent", coin, nil, "r", ErrInvalidRateSources, "rate_sources is required"},
		{"no reason", coin, map[string]string{"kraken": "TRXUSD"}, " ", ErrInvalidRateSources, "reason"},
		{"unknown coin", uuid.New(), map[string]string{"kraken": "TRXUSD"}, "r", ErrCoinNotFound, ""},
		{"another coin's instrument", coin, map[string]string{"bitstamp": "trxusd"}, "r", ErrRateSourceTaken, "trx2"},
	} {
		_, err := SetCoinRateSources(context.Background(), db, SetCoinRateSourcesRequest{
			CoinID: tc.coin, RateSources: tc.sources, ConsoleDoor: sourcesDoor(t, db, tc.coin, tc.sources, tc.reason),
		})
		if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v, want %v naming %q", tc.name, err, tc.want, tc.says)
		}
	}
	for id, want := range map[uuid.UUID]string{coin: `{"kraken": "TRXUSD"}`, other: `{"bitstamp": "trxusd"}`} {
		var sources string
		if err := db.Raw(`SELECT rate_sources::text FROM coins WHERE id = ?`, id).Scan(&sources).Error; err != nil {
			t.Fatal(err)
		}
		if sources != want {
			t.Errorf("a refused edit changed %s's sources to %s", id, sources)
		}
	}
	var audits int64
	if err := db.Raw(`SELECT count(*) FROM audit_events WHERE action = 'coin.rate_sources'`).Scan(&audits).Error; err != nil {
		t.Fatal(err)
	}
	if audits != 0 {
		t.Fatalf("a refused edit left %d audit rows", audits)
	}
}
