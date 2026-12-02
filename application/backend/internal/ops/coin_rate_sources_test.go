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

	"fiatless/internal/rates"
	"fiatless/internal/testutil"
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
			CoinCode: asset.CoinCode, Provider: "kraken", Instrument: asset.Instrument, QuoteCurrency: "USD",
			Price: decimal.NewFromInt(65000), ReceivedAt: now, SourceUpdatedAt: &now,
		})
	}
	p.asked = append(p.asked, poll)
	return observations, nil
}

func pricedCoin(t *testing.T, db *gorm.DB, code, meta string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol, meta, logo_url)
		VALUES (?, ?, 'Coin', upper(?), ?::jsonb, '/static/x.svg')`, id, code, code, meta)
	return id
}

func setSources(db *gorm.DB, coin uuid.UUID, sources map[string]string) (CoinRateSources, error) {
	return SetCoinRateSources(context.Background(), db, SetCoinRateSourcesRequest{
		CoinID: coin, RateSources: sources, Operator: "operator:console", Reason: "the venue renamed its pair",
	})
}

// The collector reads mappings at each poll: an edit reaches the next one with no restart.
func TestTheNextPollAsksTheEditedInstrument(t *testing.T) {
	db := testutilDB(t)
	coin := pricedCoin(t, db, "btc", `{"rate_sources":{"kraken":"XXBTZUSD"}}`)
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
		if _, err := setSources(runtime, coin, map[string]string{"kraken": "XBTUSD", "bitstamp": "btcusd"}); err != nil {
			t.Fatal(err)
		}
		poll()
	})
	if len(provider.asked) != 2 || strings.Join(provider.asked[0], ",") != "btc:XXBTZUSD" ||
		strings.Join(provider.asked[1], ",") != "btc:XBTUSD" {
		t.Fatalf("the polls asked %q, want btc:XXBTZUSD then btc:XBTUSD", provider.asked)
	}
}

// Only rate_sources changes; the rest of meta, the code and the audit row's before and after are what they were.
func TestSettingPriceSourcesReplacesTheMappingAndNothingElse(t *testing.T) {
	db := testutilDB(t)
	coin := pricedCoin(t, db, "eth", `{"rate_sources":{"kraken":"XETHZUSD","gemini":"ethusd"},"note":"kept"}`)
	set, err := setSources(db, coin, map[string]string{"kraken": "", "gemini": "ethusd", "btse": "ETH-USD"})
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
		Meta                  string
	}
	if err := db.Raw(`SELECT code, symbol, logo_url, meta::text AS meta FROM coins WHERE id = ?`, coin).
		Scan(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Code != "eth" || stored.Symbol != "ETH" || stored.LogoURL != "/static/x.svg" ||
		stored.Meta != `{"note": "kept", "rate_sources": {"btse": "ETH-USD", "gemini": "ethusd"}}` {
		t.Fatalf("the coin is %+v", stored)
	}
	var audit struct {
		ActorID, TargetID, Before, After, Reason string
	}
	if err := db.Raw(`SELECT actor_id, target_id, before_state::text AS before, after_state::text AS after,
		       metadata->>'reason' AS reason
		  FROM audit_events WHERE id = ? AND action = 'coin.rate_sources'`, set.AuditEventID).Scan(&audit).Error; err != nil {
		t.Fatal(err)
	}
	if audit.ActorID != "operator:console" || audit.TargetID != "eth" || audit.Reason != "the venue renamed its pair" ||
		audit.Before != `{"rate_sources": {"gemini": "ethusd", "kraken": "XETHZUSD"}}` ||
		audit.After != `{"rate_sources": {"btse": "ETH-USD", "gemini": "ethusd"}}` {
		t.Fatalf("the audit row is %+v", audit)
	}

	// Every provider empty leaves the coin unquoted, and a meta that was no object becomes one.
	bare := pricedCoin(t, db, "bare", `null`)
	if _, err := setSources(db, bare, map[string]string{"kraken": ""}); err != nil {
		t.Fatal(err)
	}
	var meta string
	if err := db.Raw(`SELECT meta::text FROM coins WHERE id = ?`, bare).Scan(&meta).Error; err != nil {
		t.Fatal(err)
	}
	if meta != `{"rate_sources": {}}` {
		t.Fatalf("bare meta = %s", meta)
	}
}

func TestPriceSourcesTheCollectorCouldNotUseAreRefused(t *testing.T) {
	db := testutilDB(t)
	coin := pricedCoin(t, db, "trx", `{"rate_sources":{"kraken":"TRXUSD"}}`)
	other := pricedCoin(t, db, "trx2", `{"rate_sources":{"bitstamp":"trxusd"}}`)
	for _, tc := range []struct {
		name    string
		coin    uuid.UUID
		sources map[string]string
		reason  string
		want    error
		says    string
	}{
		{"unknown provider", coin, map[string]string{"binance": "TRXUSDT"}, "r", ErrInvalidRateSources, "rate_sources.binance"},
		{"retired provider", coin, map[string]string{"coinranking": "qUhEFk1I61atv"}, "r", ErrInvalidRateSources, "rate_sources.coinranking"},
		{"another venue's spelling", coin, map[string]string{"gemini": "TRXUSD"}, "r", ErrInvalidRateSources, "rate_sources.gemini: expected"},
		{"no mapping sent", coin, nil, "r", ErrInvalidRateSources, "rate_sources is required"},
		{"no reason", coin, map[string]string{"kraken": "TRXUSD"}, " ", ErrInvalidRateSources, "reason"},
		{"unknown coin", uuid.New(), map[string]string{"kraken": "TRXUSD"}, "r", ErrCoinNotFound, ""},
		{"another coin's instrument", coin, map[string]string{"bitstamp": "trxusd"}, "r", ErrRateSourceTaken, "trx2"},
	} {
		_, err := SetCoinRateSources(context.Background(), db, SetCoinRateSourcesRequest{
			CoinID: tc.coin, RateSources: tc.sources, Operator: "operator:console", Reason: tc.reason,
		})
		if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v, want %v naming %q", tc.name, err, tc.want, tc.says)
		}
	}
	for id, want := range map[uuid.UUID]string{coin: `{"kraken": "TRXUSD"}`, other: `{"bitstamp": "trxusd"}`} {
		var sources string
		if err := db.Raw(`SELECT (meta->'rate_sources')::text FROM coins WHERE id = ?`, id).Scan(&sources).Error; err != nil {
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
