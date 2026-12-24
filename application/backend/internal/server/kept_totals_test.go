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
	for _, drift := range []struct{ kept, write, repair string }{
		{"ledger_account_balances",
			`INSERT INTO ledger_account_balances (ledger_account_id, posted)
			 SELECT id, 1 FROM ledger_accounts WHERE blockchain_id = @network`,
			`DELETE FROM ledger_account_balances WHERE ledger_account_id IN (
			     SELECT id FROM ledger_accounts WHERE blockchain_id = @network)`},
		{"chain_address_balances",
			`INSERT INTO chain_address_balances (blockchain_id, chain_asset_id, address, confirmed_amount)
			 VALUES (@network, @asset, 'drifted', 1)`,
			`DELETE FROM chain_address_balances WHERE blockchain_id = @network AND address = 'drifted'`},
		{"treasury_posted_balances",
			`INSERT INTO treasury_posted_balances AS kept (blockchain_id, chain_asset_id, posted) VALUES (@network, @asset, 1)
			 ON CONFLICT (blockchain_id, chain_asset_id) DO UPDATE SET posted = kept.posted + 1`,
			`UPDATE treasury_posted_balances SET posted = posted - 1 WHERE blockchain_id = @network`},
		{"wallet_movements",
			`UPDATE wallet_movements SET amount = amount + 1 WHERE blockchain_id = @network`,
			`UPDATE wallet_movements SET amount = amount - 1 WHERE blockchain_id = @network`},
		{"wallet_activity",
			`UPDATE wallet_activity SET last_activity_at = last_activity_at + interval '1 day' WHERE blockchain_id = @network`,
			`UPDATE wallet_activity SET last_activity_at = last_activity_at - interval '1 day' WHERE blockchain_id = @network`},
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
			if drift.kept == "ledger_account_balances" {
				ofNetwork = `ledger_account_id IN (SELECT id FROM ledger_accounts WHERE blockchain_id = @network)`
			}
			if err := db.Raw(`SELECT count(*) FROM `+drift.kept+` WHERE `+ofNetwork, names).
				Scan(&rows).Error; err != nil || (rows == 0 && !strings.Contains(drift.write, "INSERT INTO "+drift.kept)) {
				t.Fatalf("premise: the network holds %d rows of %s to write past (%v)", rows, drift.kept, err)
			}

			testutil.WithTriggersDisabled(t, db, drift.kept, func(tx *gorm.DB) {
				testutil.MustExec(t, tx, drift.write, names)
			})
			// The custody checks after the test read the history again.
			t.Cleanup(func() {
				testutil.WithTriggersDisabled(t, db, drift.kept, func(tx *gorm.DB) {
					testutil.MustExec(t, tx, drift.repair, names)
				})
			})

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
