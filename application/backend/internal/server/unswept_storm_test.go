package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fiatless/internal/testutil"
)

// The unswept read, whose cost grows with the window, runs beside the scrape: while the next one waits (here behind a
// lock on the credits), a scrape serves the newest read aged to now inside its budget, fails as an unreadable gauge
// does once that read is unsweptStale old, and serves the next read once it finishes.
func TestAScrapeServesTheNewestUnsweptReadWhileTheNextRuns(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	db, n := evmMoneyNetwork(t)
	n.sweepPolicy(t)
	n.deposit(t, n.depositWallet(t), time.Hour)
	collector := newMetricsCollector(openRuntimeDatabase(t, db), nil, nil)
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	collector.now = func() time.Time { return time.Unix(0, clock.Load()) }
	advance := func(by time.Duration) { clock.Add(int64(by)) }
	render := func() (string, error) {
		collector.mu.Lock()
		collector.expires = time.Time{}
		collector.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), metricsTimeout)
		defer cancel()
		return collector.render(ctx)
	}

	rendered, err := render()
	if err != nil {
		t.Fatalf("the first scrape: %v", err)
	}
	requireGauge(t, rendered, unsweptSeries(n), time.Hour.Seconds(), ageSlack)

	blocker := db.Begin()
	defer blocker.Rollback()
	// The table the read reads: a lock on any other leaves the next read racing the scrape.
	if err := blocker.Exec(`LOCK TABLE unswept_deposit_credits IN ACCESS EXCLUSIVE MODE`).Error; err != nil {
		t.Fatal(err)
	}
	advance(unsweptRefresh)
	started := time.Now()
	if rendered, err = render(); err != nil {
		t.Fatalf("a scrape while the next read waits: %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("the scrape took %s: it waited for the read", elapsed)
	}
	requireGauge(t, rendered, unsweptSeries(n), (time.Hour + unsweptRefresh).Seconds(), ageSlack)
	collector.unswept.mu.Lock()
	running := collector.unswept.running
	collector.unswept.mu.Unlock()
	if running == nil {
		t.Fatal("premise: no next read was started")
	}

	advance(unsweptStale)
	if _, err := render(); err == nil || !strings.Contains(err.Error(), "no read has finished") {
		t.Fatalf("a scrape past the stale read = %v, want it refused", err)
	}
	blocker.Rollback()
	<-running
	if rendered, err = render(); err != nil {
		t.Fatalf("a scrape after the next read: %v", err)
	}
	requireGauge(t, rendered, unsweptSeries(n), time.Hour.Seconds(), ageSlack)
}

// Attacker-sized: 20,000 dust credits on a swept asset, each in a transaction of its own, read on the statistics from
// before them. Each credit's transaction is found by its key, never among every confirmed transaction of the network.
func TestTheUnsweptGaugeFitsTheScrapeUnderACreditStorm(t *testing.T) {
	testutil.Budget(t)
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	db, n := evmMoneyNetwork(t)
	// Statistics of a young network, from before its history and the storm: every table here looks tiny.
	mustSeed(t, db, `ANALYZE`)
	for _, table := range []string{"chain_transactions", "chain_events", "chain_effects"} {
		mustSeed(t, db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	n.history(t, 2000)
	n.sweepPolicy(t)
	wallet := n.depositWallet(t)
	seed := n.blockchainID.String()
	mustSeed(t, db, fmt.Sprintf(`
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_position, state,
			effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, required_position,
			confirmed_at, confirmation_calculated_at, scanner_stale, created_at, updated_at
		)
		SELECT md5(? || ':dust-tx:' || i)::uuid, ?, '0x' || lpad(to_hex(5000000 + i), 64, '0'), 100, 'confirmed',
		       ?, ?, 'count', %d, %d, 0, 100, %d, now() - interval '1 hour', now(), false,
		       now() - interval '1 hour', now() - interval '1 hour'
		  FROM generate_series(1, 20000) AS i`, moneyConfirmations, moneyConfirmations, 100+moneyConfirmations-1),
		seed, n.blockchainID, n.policyID, n.policyVersion)
	mustSeed(t, db, `
		INSERT INTO chain_events (
			id, blockchain_id, chain_transaction_id, event_key, tx_id, event_kind,
			source, status, finality, allowlist_revision, event_time
		)
		SELECT md5(? || ':dust-event:' || i)::uuid, ?, md5(? || ':dust-tx:' || i)::uuid, 'dust:' || i, 'dust:' || i,
		       'transfer', 'indexer', 'canonical', 'confirmed', ?, now() - interval '1 hour'
		  FROM generate_series(1, 20000) AS i`, seed, n.blockchainID, seed, n.revision)
	// The credits' write keeps the gauge's list: each credit read by key, never every sweep item of the network per credit
	// (8 minutes here as an anti-join) nor every confirmed transaction of it (over 2 minutes); about 1 s.
	written := time.Now()
	mustSeed(t, db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind, created_at
		)
		SELECT md5(? || ':dust-effect:' || i)::uuid, ?, md5(? || ':dust-event:' || i)::uuid, 'dust:' || i || ':0', 0, ?,
		       ?, ?, 0.000001, '1', 'balance_delta', now() - interval '1 hour'
		  FROM generate_series(1, 20000) AS i`, seed, n.blockchainID, seed, n.assetID, wallet.walletID, wallet.address)
	t.Logf("the 20,000 credits were written in %s", time.Since(written))
	if took := time.Since(written); took > time.Minute {
		t.Fatalf("writing 20,000 credits took %s: keeping the gauge's list reads more than each credit's own rows", took)
	}

	// Whatever plan the statistics choose, the arm reads the kept credits by index and never the week's history (the
	// Bitcoin arm has its own test).
	evm, _, _ := strings.Cut(unsweptDepositsQuery, "\nUNION ALL")
	var plan string
	if err := db.Raw(`EXPLAIN (FORMAT JSON) ` + evm).Row().Scan(&plan); err != nil {
		t.Fatalf("plan the unswept deposits: %v", err)
	}
	var nodes []map[string]any
	if err := json.Unmarshal([]byte(plan), &nodes); err != nil {
		t.Fatal(err)
	}
	kept := 0
	walkPlan(nodes[0]["Plan"].(map[string]any), "", func(node map[string]any, _ string) {
		switch node["Relation Name"] {
		case "chain_effects", "chain_events", "chain_transactions", "evm_sweep_items", "evm_sweep_leg_executions":
			t.Fatalf("the unswept deposits read %s, the history:\n%s", node["Relation Name"], plan)
		case "unswept_deposit_credits":
			kept++
			if index, _ := node["Index Name"].(string); index != "idx_unswept_deposit_credits_oldest" {
				t.Fatalf("the unswept deposits read the kept credits by %q, not each asset's oldest:\n%s", index, plan)
			}
		}
	})
	if kept == 0 {
		t.Fatalf("the plan reads no kept credit; the check would pass vacuously:\n%s", plan)
	}

	started := time.Now()
	rendered := renderAsRuntime(t, db, nil)
	elapsed := time.Since(started)
	t.Logf("the scrape read 20,000 dust credits in %s", elapsed)
	requireGauge(t, rendered, unsweptSeries(n), time.Hour.Seconds(), ageSlack)
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("the scrape took %s of its %s", elapsed, metricsTimeout)
	}

	// The kept totals pass sums the whole history beside the scrape: every comparison finishes inside its budget.
	collector := newMetricsCollector(openRuntimeDatabase(t, db), nil, nil)
	started = time.Now()
	collector.checkKeptTotals(context.Background())
	elapsed = time.Since(started)
	t.Logf("the kept totals pass compared the storm's history in %s", elapsed)
	if collector.kept.checked.IsZero() {
		t.Fatal("a comparison of the storm's history ran out of its budget; the pass is incomplete")
	}
	for _, check := range keptTotalsChecks {
		requireGauge(t, renderPrometheusText(collector.keptTotalsDrift()), driftSeries(check.kept, n.blockchainID), 0, 0)
	}
	// About 0.4 s on this host; a comparison that rescans the network for each credit took 14 s here.
	if elapsed > 3*time.Second {
		t.Fatalf("the pass took %s over 22,000 rows: a comparison grows faster than the network's history", elapsed)
	}
}
