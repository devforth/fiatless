package server

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

func driftSeries(kept string, network uuid.UUID) string {
	return fmt.Sprintf(`fiatless_kept_totals_drifted{kept="%s",network_id="%s"}`, kept, network)
}

// A network whose deposit moved a wallet, with the ledger account a posting would open.
func keptTotalsNetwork(t *testing.T) (*gorm.DB, *moneyNetwork) {
	t.Helper()
	db, n := evmMoneyNetwork(t)
	// It holds no posting, so its kept total is none.
	mustSeed(t, db, `INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id) VALUES (gen_random_uuid(), ?, ?)`,
		n.blockchainID, n.assetID)
	n.deposit(t, n.depositWallet(t), time.Hour)
	return db, n
}

// Past the series bound a pass reads only the first networks, so it never counts as complete and the age alert fires.
func TestAKeptTotalsPassPastTheSeriesBoundIsNeverComplete(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	bound := metricsMaxSeries / len(keptTotalsChecks)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		SELECT gen_random_uuid(), chain_id, name, symbol, 'spare-' || spare
		  FROM blockchains CROSS JOIN generate_series(1, @spares) AS spare WHERE id = @network`,
		map[string]any{"network": n.blockchainID, "spares": bound})
	collector := newMetricsCollector(openRuntimeDatabase(t, db), nil, nil)
	collector.checkKeptTotals(t.Context())
	rendered := renderPrometheusText(collector.keptTotalsDrift())
	requireGauge(t, rendered, "fiatless_kept_totals_checked_seconds", -1, 0)
	if series := strings.Count(rendered, "\nfiatless_kept_totals_drifted{"); series != bound*len(keptTotalsChecks) {
		t.Fatalf("the pass exported %d drift series, want %d", series, bound*len(keptTotalsChecks))
	}
}

// Each kept total written past its trigger is counted against its own network and kept table alone; with nothing
// written past them, every series of every network reads 0.
func TestTheDriftGaugeCountsEveryKeptTotalThatPartsFromItsHistory(t *testing.T) {
	for _, drift := range []struct{ kept, table, write, repair string }{
		{"ledger_account_balances", "ledger_account_balances",
			`INSERT INTO ledger_account_balances (ledger_account_id, posted)
			 SELECT id, 1 FROM ledger_accounts WHERE blockchain_id = @network`,
			`DELETE FROM ledger_account_balances WHERE ledger_account_id IN (
			     SELECT id FROM ledger_accounts WHERE blockchain_id = @network)`},
		{"chain_address_balances", "chain_address_balances",
			`INSERT INTO chain_address_balances (blockchain_id, chain_asset_id, address, confirmed_amount)
			 VALUES (@network, @asset, 'drifted', 1)`,
			`DELETE FROM chain_address_balances WHERE blockchain_id = @network AND address = 'drifted'`},
		{"treasury_posted", "ledger_account_balances",
			`INSERT INTO ledger_account_balances (ledger_account_id, posted, treasury_posted)
			 SELECT id, 0, 1 FROM ledger_accounts WHERE blockchain_id = @network`,
			`DELETE FROM ledger_account_balances WHERE ledger_account_id IN (
			     SELECT id FROM ledger_accounts WHERE blockchain_id = @network)`},
		{"wallet_movements", "wallet_movements",
			`UPDATE wallet_movements SET amount = amount + 1 WHERE blockchain_id = @network`,
			`UPDATE wallet_movements SET amount = amount - 1 WHERE blockchain_id = @network`},
	} {
		t.Run(drift.kept, func(t *testing.T) {
			db, n := keptTotalsNetwork(t)
			quiet := seedMoneyNetwork(t, db, "84532")
			names := map[string]any{"network": n.blockchainID, "asset": n.assetID}
			collector := newMetricsCollector(openRuntimeDatabase(t, db), nil, nil)
			read := func() string {
				collector.checkKeptTotals(t.Context())
				return renderPrometheusText(collector.keptTotalsDrift())
			}

			before := read()
			for _, check := range keptTotalsChecks {
				for _, network := range []uuid.UUID{n.blockchainID, quiet.blockchainID} {
					requireGauge(t, before, driftSeries(check.kept, network), 0, 0)
				}
			}
			var rows int64
			ofNetwork := `blockchain_id = @network`
			if drift.table == "ledger_account_balances" {
				ofNetwork = `ledger_account_id IN (SELECT id FROM ledger_accounts WHERE blockchain_id = @network)`
			}
			if err := db.Raw(`SELECT count(*) FROM `+drift.table+` WHERE `+ofNetwork, names).
				Scan(&rows).Error; err != nil || (rows == 0 && !strings.Contains(drift.write, "INSERT INTO "+drift.table)) {
				t.Fatalf("premise: the network holds %d rows of %s to write past (%v)", rows, drift.table, err)
			}

			testutil.MustExec(t, db, drift.write, names)
			// The custody checks after the test read the history again.
			t.Cleanup(func() { testutil.MustExec(t, db, drift.repair, names) })

			after := read()
			for _, check := range keptTotalsChecks {
				want := 0.0
				if check.kept == drift.kept {
					want = 1
				}
				requireGauge(t, after, driftSeries(check.kept, n.blockchainID), want, 0)
				requireGauge(t, after, driftSeries(check.kept, quiet.blockchainID), 0, 0)
			}
			if age, ok := gaugeValue(after, "fiatless_kept_totals_checked_seconds"); !ok || age < 0 {
				t.Fatalf("a complete pass left its age at %v (%t):\n%s", age, ok, after)
			}
		})
	}
}

// A mark that is wrong is named even where the kept sum agrees with it, or is right in spite of it: the check works out
// each posting's side from its effect, the binding and the gaps.
func TestTheDriftGaugeFindsAPostingMarkedForTheWrongSide(t *testing.T) {
	db, n := keptTotalsNetwork(t)
	names := map[string]any{"network": n.blockchainID, "asset": n.assetID}
	collector := newMetricsCollector(openRuntimeDatabase(t, db), nil, nil)
	require := func(when string, want float64) {
		t.Helper()
		collector.checkKeptTotals(t.Context())
		rendered := renderPrometheusText(collector.keptTotalsDrift())
		if got, ok := gaugeValue(rendered, driftSeries("treasury_posted", n.blockchainID)); !ok || got != want {
			t.Errorf("%s: the treasury's drift reads %v (%t), want %v", when, got, ok, want)
		}
	}
	mark := func(to string) {
		testutil.WithTriggersDisabled(t, db, "ledger_postings", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `UPDATE ledger_postings SET at_treasury = `+to+` WHERE blockchain_id = @network`, names)
		})
	}
	testutil.MustExec(t, db, `
		INSERT INTO ledger_postings (id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
		       source_type, chain_effect_id, created_by, effective_at)
		SELECT gen_random_uuid(), account.id, effect.blockchain_id, effect.chain_asset_id, 'credit', effect.amount,
		       'chain_effect', 'chain_effect', effect.id, 'kept-totals-test', now()
		  FROM chain_effects AS effect JOIN ledger_accounts AS account ON account.chain_asset_id = effect.chain_asset_id
		 WHERE effect.blockchain_id = @network AND effect.chain_asset_id = @asset AND effect.amount > 0`, names)
	// A customer's money with no effect behind it: a deposit gap credited, and the credit taken back.
	names["credit"], names["audit"], names["reversal"] = uuid.New(), uuid.New(), uuid.New()
	for _, statement := range []string{
		`INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		 VALUES (@audit, 'system', 'kept-totals-test', 'test', 'test', 'x', clock_timestamp()),
		        (@reversal, 'system', 'kept-totals-test', 'test', 'test', 'x', clock_timestamp())`,
		`INSERT INTO ledger_postings (id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
		        source_type, at_treasury, audit_event_id, created_by, effective_at)
		 SELECT @credit, id, blockchain_id, chain_asset_id, 'credit', 3, 'adjustment', 'operator_adjustment', false,
		        @audit, 'kept-totals-test', now()
		   FROM ledger_accounts WHERE blockchain_id = @network AND chain_asset_id = @asset`,
		`INSERT INTO deposit_gap_incidents (blockchain_id, deposit_wallet_id, chain_asset_id, kind, position,
		        chain_balance, ledger_balance, delta)
		 SELECT blockchain_id, id, @asset, 'deposit_gap', 1, 3, 0, 3 FROM deposit_wallets WHERE blockchain_id = @network`,
		`UPDATE deposit_gap_incidents SET status = 'credited', closed_at = clock_timestamp(), posting_id = @credit,
		        audit_event_id = @audit, console_audit_event_id = @audit, credited_by = 'test', credit_reason = 'test'
		  WHERE blockchain_id = @network`,
		`INSERT INTO ledger_postings (id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
		        source_type, audit_event_id, reverses_posting_id, created_by, effective_at)
		 SELECT @reversal, ledger_account_id, blockchain_id, chain_asset_id, 'debit', amount, 'reversal', 'reversal',
		        @reversal, id, 'kept-totals-test', now()
		   FROM ledger_postings WHERE id = @credit`,
	} {
		testutil.MustExec(t, db, statement, names)
	}
	require("a deposit and a gap credit posted, the credit reversed", 0)
	mark("true")
	require("its mark turned, the sum as it was", 1)
	testutil.MustExec(t, db, `UPDATE ledger_account_balances SET treasury_posted = posted`)
	require("the sum counting it too", 1)
	mark("false")
	require("the mark right again, the sum still wrong", 1)
	testutil.MustExec(t, db, `UPDATE ledger_account_balances SET treasury_posted = 0`)
	require("both right", 0)
}
