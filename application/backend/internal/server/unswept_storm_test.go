package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The unswept read, whose cost grows with the window, runs beside the scrape: while the next one waits (here behind a
// lock on the verdicts), a scrape serves the newest read aged to now inside its budget, fails as an unreadable gauge
// does once that read is unsweptStale old, and serves the next read once it finishes.
func TestAScrapeServesTheNewestUnsweptReadWhileTheNextRuns(t *testing.T) {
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
	// A table the read alone reads: a lock on another stops the scrape, or leaves the next read racing it.
	if err := blocker.Exec(`LOCK TABLE sweep_verdicts IN ACCESS EXCLUSIVE MODE`).Error; err != nil {
		t.Fatal(err)
	}
	advance(unsweptDepositsRefresh)
	started := time.Now()
	if rendered, err = render(); err != nil {
		t.Fatalf("a scrape while the next read waits: %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("the scrape took %s: it waited for the read", elapsed)
	}
	requireGauge(t, rendered, unsweptSeries(n), (time.Hour + unsweptDepositsRefresh).Seconds(), ageSlack)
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

	db, n := evmMoneyNetwork(t)
	// Statistics of a young network, from before its history and the storm: every table here looks tiny.
	mustSeed(t, db, `ANALYZE`)
	n.history(t, 2000)
	n.sweepPolicy(t)
	wallet := n.depositWallet(t)
	seed := n.blockchainID.String()
	mustSeed(t, db, fmt.Sprintf(`
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_position, state,
			effective_policy_id, effective_policy_version,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, required_position,
			confirmed_at, confirmation_calculated_at, scanner_stale, created_at, updated_at
		)
		SELECT md5(? || ':dust-tx:' || i)::uuid, ?, '0x' || lpad(to_hex(5000000 + i), 64, '0'), 100, 'confirmed',
		       ?, ?, %d, %d, 0, 100, %d, now() - interval '1 hour', now(), false,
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
	mustSeed(t, db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind, created_at
		)
		SELECT md5(? || ':dust-effect:' || i)::uuid, ?, md5(? || ':dust-event:' || i)::uuid, 'dust:' || i || ':0', 0, ?,
		       ?, ?, 0.000001, '1', 'balance_delta', now() - interval '1 hour'
		  FROM generate_series(1, 20000) AS i`, seed, n.blockchainID, seed, n.assetID, wallet.walletID, wallet.address)
	// The shop released every one of them.
	testutil.WithTriggersDisabled(t, db, "payment_holds", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO payment_holds (
				blockchain_id, chain_transaction_id, deposit_wallet_id, chain_asset_id, amount, status, answered_at)
			SELECT ?, md5(? || ':dust-tx:' || i)::uuid, ?, ?, 0.000001, 'released', now() - interval '1 hour'
			  FROM generate_series(1, 20000) AS i`, n.blockchainID, seed, wallet.depositID, n.assetID)
	})
	// Runs before the database's own invariant checks, which read the whole history: on these statistics, minutes.
	t.Cleanup(func() { mustSeed(t, db, `ANALYZE`) })

	// Whatever plan the statistics choose, the arm reads the window's credits by index and each one's event and
	// transaction by id (the Bitcoin arm has its own test).
	evm, _, _ := strings.Cut(unsweptDepositsQuery, "\nUNION ALL")
	var plan string
	if err := db.Raw(`EXPLAIN (FORMAT JSON) ` + evm).Row().Scan(&plan); err != nil {
		t.Fatalf("plan the unswept deposits: %v", err)
	}
	var nodes []map[string]any
	if err := json.Unmarshal([]byte(plan), &nodes); err != nil {
		t.Fatal(err)
	}
	conditions := map[string]string{}
	walkPlan(nodes[0]["Plan"].(map[string]any), "", func(node map[string]any, relation string) {
		condition, _ := node["Index Cond"].(string)
		// The payment of an open hold, beside the credit's own transaction.
		if alias, _ := node["Alias"].(string); strings.HasPrefix(alias, "payment") && relation == "chain_transactions" {
			if !strings.HasPrefix(condition, "(id = ") {
				t.Fatalf("the unswept deposits read a held payment by %q, not by its key:\n%s", condition, plan)
			}
			return
		}
		if condition != "" {
			conditions[relation] = condition
		}
	})
	for relation, condition := range map[string]string{
		"chain_effects":      "(created_at > (now() - '7 days'::interval))",
		"chain_events":       "(id = credit.event_id)",
		"chain_transactions": "(id = event.chain_transaction_id)",
	} {
		if conditions[relation] != condition {
			t.Fatalf("the unswept deposits read %s by %q, want %q:\n%s", relation, conditions[relation], condition, plan)
		}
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

// The SQL block that starts at marker on a page of operate/alerts.
func runbookSQL(t *testing.T, page, marker string) string {
	t.Helper()
	runbook, err := os.ReadFile("../../../frontend/docs-site/operate/alerts/" + page)
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(runbook), marker)
	block, _, found := strings.Cut(string(runbook)[max(start, 0):], "```")
	if start < 0 || !found {
		t.Fatalf("the runbook has no SQL block starting %q", marker)
	}
	return block
}

// The runbook's look at a deposit not swept names its wallet's newest sweep and the planner's verdict, its asset's only.
// A sweep or a verdict from before the shop released the payment does not handle it.
func TestTheRunbookNamesTheNewestSweepAndVerdictBehindADepositNotSwept(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	n.sweepPolicy(t)
	token := n.admitToken(t)
	wallet := n.depositWallet(t)
	n.deposit(t, wallet, 4*time.Hour)
	stale := n.sweep(t, wallet, "failed", 3*time.Hour, 2*time.Hour, "", "")
	newer := n.sweep(t, wallet, "queued", time.Hour, 0, "", "token_refused")
	testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE withdrawals SET failure_code = 'sweep_stale' WHERE id = ?`, stale)
		testutil.MustExec(t, tx, `UPDATE withdrawals SET chain_asset_id = ? WHERE id = ?`, token, newer)
	})
	testutil.MustExec(t, db, `INSERT INTO sweep_verdicts (deposit_wallet_id, chain_asset_id, verdict) VALUES (?, ?, ?)`,
		wallet.depositID, n.assetID, "fee_above_cap")
	// Handled, or waiting for the shop: none is listed.
	swept, dust := n.depositWallet(t), n.depositWallet(t)
	n.deposit(t, swept, 5*time.Hour)
	n.endedSweep(t, swept, n.assetID, "confirmed", 4*time.Hour)
	n.deposit(t, dust, 5*time.Hour)
	n.verdict(t, dust, n.assetID, "below_threshold", 4*time.Hour)
	n.held(t, n.depositWallet(t), 5*time.Hour)
	// Released since, so neither handled: both are listed, the older first.
	sweptBefore, emptyBefore := n.depositWallet(t), n.depositWallet(t)
	n.held(t, sweptBefore, 7*time.Hour)
	n.endedSweep(t, sweptBefore, n.assetID, "confirmed", 2*time.Hour)
	n.release(t, sweptBefore, time.Hour)
	n.held(t, emptyBefore, 6*time.Hour)
	n.verdict(t, emptyBefore, n.assetID, "zero_balance", 2*time.Hour)
	n.release(t, emptyBefore, time.Hour)
	query := strings.ReplaceAll(runbookSQL(t, "sweeps.md",
		"-- The newest sweep and planner verdict behind each deposit not swept"), "'<network id>'", "?")
	var rows []struct {
		Address       string  `gorm:"column:address"`
		NewestSweep   *string `gorm:"column:newest_sweep"`
		NewestVerdict *string `gorm:"column:newest_verdict"`
	}
	if err := db.Raw(query, n.blockchainID).Scan(&rows).Error; err != nil {
		t.Fatalf("the runbook's query: %v", err)
	}
	if len(rows) != 3 || rows[0].Address != sweptBefore.address || rows[1].Address != emptyBefore.address {
		t.Fatalf("the runbook's query answered %+v, want both released payments and the deposit", rows)
	}
	if row := rows[2]; row.Address != wallet.address || row.NewestSweep == nil ||
		*row.NewestSweep != "failed sweep_stale" || row.NewestVerdict == nil ||
		!strings.HasPrefix(*row.NewestVerdict, "fee_above_cap at ") {
		t.Fatalf("the runbook's query answered %+v, want the deposit with its asset's failed sweep and verdict", row)
	}
}
