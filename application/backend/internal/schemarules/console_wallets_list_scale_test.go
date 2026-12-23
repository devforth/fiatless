package schemarules

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The Wallets list beside 200,000 customers, each paid by a settled and a pending airdrop, 50,000 of them holding 20
// older movements of an asset a search may name alone, a treasury of 100,000 of those, and 200 open deposit gaps: every
// statement of api/wallets.sql.json, as the console's role with its 60 s and JIT off, on statistics from before the
// airdrops, on none but one table's, on none and on fresh ones. No read touches the effects or events; unsearched none
// reads the movements, and the chain and address orders read the kept dates of their page's rows alone; a search scans
// the movements once or probes each wallet's by the asset's key, never by their time through its every movement, on
// fresh statistics by the key alone, and reads the gaps once. Each answers within 3 s.
// FIATLESS_WALLETS_LIST_WALLETS raises the wallets, each further one with a movement written past the guard, and the
// wait is then only logged.
func TestTheWalletsListAnswersEverySortSearchAndCountAtScale(t *testing.T) {
	testutil.Budget(t)
	// Millions of rows: a server of its own on disk, never a server's memory.
	testutil.StartOwnDiskPostgres(t)
	const customers, page, wait = 200000, 25, 3 * time.Second
	wallets := customers
	if value := os.Getenv("FIATLESS_WALLETS_LIST_WALLETS"); value != "" {
		var err error
		if wallets, err = strconv.Atoi(value); err != nil || wallets < customers {
			t.Fatalf("FIATLESS_WALLETS_LIST_WALLETS=%q is no count of %d or more", value, customers)
		}
	}
	f, payment, _, _ := seedAirdrops(t, customers, 1, 1, 10)
	other := f.tokenCoin(t, "WLO")
	// Movements of transactions the database never saw: only a search reads them, and they date nothing.
	testutil.WithTriggersDisabled(t, f.db, "wallet_movements", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO wallet_movements (wallet_id, chain_asset_id, chain_transaction_id, blockchain_id, amount, event_time,
			    block_position)
			SELECT held.id, ?, gen_random_uuid(), ?, 1, timestamptz '2020-01-01 00:00:00+00' + make_interval(secs => n), 1
			  FROM (SELECT id FROM wallets WHERE address LIKE 'TConsoleScaleCustomer%' ORDER BY address LIMIT 50000) AS held
			 CROSS JOIN generate_series(1, 20) AS n`, other, f.blockchainID)
		mustExec(t, tx, `
			INSERT INTO wallet_movements (wallet_id, chain_asset_id, chain_transaction_id, blockchain_id, amount, event_time,
			    block_position)
			SELECT ?, ?, gen_random_uuid(), ?, -1, timestamptz '2020-01-01 00:00:00+00' + make_interval(secs => n), 1
			  FROM generate_series(1, 100000) AS n`, f.walletID, other, f.blockchainID)
		if extra := wallets - customers; extra > 0 {
			mustExec(t, tx, `
				INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
				SELECT gen_random_uuid(), 'TWalletsListScale' || lpad(n::text, 17, '0'), meta_id, 900000 + n,
				       'm/44h/195h/0h/0/' || (900000 + n)
				  FROM wallets, generate_series(1, ?) AS n WHERE id = ?`, extra, f.walletID)
			mustExec(t, tx, `
				INSERT INTO wallet_movements (wallet_id, chain_asset_id, chain_transaction_id, blockchain_id, amount,
				    event_time, block_position)
				SELECT id, ?, ?, ?, 1, timestamptz '2021-01-01 00:00:00+00' + make_interval(secs => derivation_index), 1
				  FROM wallets WHERE address LIKE 'TWalletsListScale%'`, f.assetID, payment, f.blockchainID)
		}
	})
	// Before the custody checks read the movements against their effects.
	t.Cleanup(func() {
		testutil.WithTriggersDisabled(t, f.db, "wallet_movements", func(tx *gorm.DB) {
			mustExec(t, tx, `DELETE FROM wallet_movements WHERE chain_asset_id = ?`, other)
			// Joined, not IN: millions of ids past work_mem are no hashed set, and each row would scan them all.
			mustExec(t, tx, `DELETE FROM wallet_movements AS moved USING wallets AS scaled
				WHERE scaled.id = moved.wallet_id AND scaled.address LIKE 'TWalletsListScale%'`)
		})
	})
	const gaps = 200
	mustExec(t, f.db, `
		INSERT INTO deposit_gap_incidents (blockchain_id, deposit_wallet_id, chain_asset_id, kind, position, chain_balance,
		    ledger_balance, delta)
		SELECT blockchain_id, id, ?, 'deposit_gap', 100, 5, 0, 5
		  FROM deposit_wallets WHERE external_id LIKE 'many-%' ORDER BY external_id LIMIT ?`, other, gaps)

	statements := walletsListStatements(t)
	var names []string
	for name := range statements {
		if strings.HasPrefix(name, "wallets ") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if len(names) < 28 {
		t.Fatalf("found %d Wallets list statements: the statements file moved", len(names))
	}
	console, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, f.db, testutil.PostgresAdminRole)), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if plain, err := console.DB(); err == nil {
			_ = plain.Close()
		}
	}()
	var all int
	if err := f.db.Raw(`SELECT count(*) FROM wallets`).Row().Scan(&all); err != nil {
		t.Fatal(err)
	}
	for _, state := range []struct{ label, sql, analyze string }{
		{"statistics from before the airdrops", "", ""},
		{"no statistics but the movements'", clearStatistics, "wallet_movements"},
		{"no statistics but the requested assets'", clearStatistics, "deposit_wallet_requested_assets"},
		{"no statistics", clearStatistics, ""}, {"fresh statistics", "VACUUM ANALYZE", ""},
	} {
		if state.sql != "" {
			mustExec(t, f.db, state.sql)
		}
		if state.analyze != "" {
			mustExec(t, f.db, `ANALYZE `+state.analyze)
		}
		slowest := time.Duration(0)
		for _, name := range names {
			sql := statements[name]
			searches := []any{nil, "%nothing%"}
			if strings.Contains(name, " balances ") && !strings.Contains(name, "no balances") {
				// One asset only some wallets hold, one every customer holds, and none.
				searches = []any{nil, "%WLO%", "%BVC%", "%nothing%"}
			}
			for _, search := range searches {
				offsets := []int{0}
				if strings.Contains(name, " rows by ") {
					offsets = []int{0, max(all-page, 0)}
				}
				for _, offset := range offsets {
					args := []any{nil, search, strings.Contains(name, "address shown"), page, offset}
					if strings.HasSuffix(name, " chains") {
						args = nil
					}
					read := walletsListScaleRead(t, console, sql, args)
					label := fmt.Sprintf("%s: %s, search %v, offset %d", state.label, name, search, offset)
					t.Logf("%s took %s, reading %d effects, %d events, %d movements, %d kept dates and %d gaps",
						label, read.took.Round(time.Millisecond), read.effects, read.events, read.movements, read.dates,
						read.gaps)
					slowest = max(slowest, read.took)
					switch {
					case read.effects+read.events > 0:
						t.Errorf("%s read %d effects and %d events: the history, not the kept rows", label, read.effects,
							read.events)
					case search == nil && read.movements > 0:
						t.Errorf("%s read %d movements unsearched", label, read.movements)
					case state.label == "fresh statistics" && read.movements > 0:
						t.Errorf("%s scanned %d movements, not looked up by the asset's key", label, read.movements)
					case search == nil && read.entries > 0:
						t.Errorf("%s read %d of the history's and the movements' index entries unsearched", label, read.entries)
					// By the asset's key one entry a wallet that holds it; an index read whole holds over a million.
					case state.label == "fresh statistics" && read.entries > 2*int64(all):
						t.Errorf("%s read %d index entries for %d wallets, not one a wallet by the asset's key", label,
							read.entries, all)
					case read.probe > 2:
						t.Errorf("%s read %.0f movements per wallet it probed, past two: each wallet's movements by "+
							"their time, not the asset's key\n%s", label, read.probe, read.plan)
					case read.gaps > 10*gaps:
						t.Errorf("%s read %d gaps, past ten per gap: per wallet, not once", label, read.gaps)
					case strings.Contains(name, " rows by ") && !strings.Contains(name, " by activity ") &&
						read.dates > page:
						t.Errorf("%s read %d kept dates for a page of %d: it joined every wallet's", label, read.dates, page)
					case wallets == customers && read.took > wait:
						t.Errorf("%s took %s, past %s", label, read.took.Round(time.Millisecond), wait)
					}
				}
			}
		}
		t.Logf("%s: the slowest Wallets list read took %s", state.label, slowest.Round(time.Millisecond))
		if t.Failed() {
			// Each further state would wait out every slow read again.
			t.FailNow()
		}
	}
}

type walletsListScaleReading struct {
	took                                    time.Duration
	effects, events, movements, dates, gaps int64
	// The effects, events and movements with their index entries: a read of an index alone reads no row.
	entries int64
	// The most movements a probe repeated per wallet read (rows and rows filtered out, per loop), and the plan.
	probe float64
	plan  string
}

// One read as the console runs it, with what it read of each table.
func walletsListScaleRead(t *testing.T, console *gorm.DB, sql string, args []any) walletsListScaleReading {
	t.Helper()
	var reading walletsListScaleReading
	tables := []string{"chain_effects", "chain_events", "wallet_movements", "wallet_activity", "deposit_gap_incidents"}
	counts := []*int64{&reading.effects, &reading.events, &reading.movements, &reading.dates, &reading.gaps}
	if err := console.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SET LOCAL statement_timeout = '60s'`).Error; err != nil {
			return err
		}
		// As the console's sessions run (admin-app src/runtimeAdmission.ts withoutJit).
		if err := tx.Exec(`SET LOCAL jit = off`).Error; err != nil {
			return err
		}
		entries := testutil.RowsRead(t, tx, tables[:3]...)
		before := make([]int64, len(tables))
		for i, table := range tables {
			before[i] = tableReads(t, tx, table)
		}
		// Executed, with its counts per plan node: a scan of the movements once is a search's price, a probe per
		// wallet that reads its every movement is not.
		started := time.Now()
		explained, bound := positional("EXPLAIN (ANALYZE, TIMING OFF, FORMAT JSON) "+sql, args...)
		if err := tx.Raw(explained, bound...).Row().Scan(&reading.plan); err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
		reading.took = time.Since(started)
		var nodes []map[string]any
		if err := json.Unmarshal([]byte(reading.plan), &nodes); err != nil || len(nodes) != 1 {
			t.Fatalf("decode the plan: %v\n%s", err, reading.plan)
		}
		var walk func(node map[string]any)
		walk = func(node map[string]any) {
			// A parallel scan's workers are loops too: only a probe repeats more than a few times.
			if loops, _ := node["Actual Loops"].(float64); node["Relation Name"] == "wallet_movements" && loops > 4 {
				read := 0.0
				for _, key := range []string{"Actual Rows", "Rows Removed by Filter", "Rows Removed by Index Recheck"} {
					value, _ := node[key].(float64)
					read += value
				}
				reading.probe = max(reading.probe, read)
			}
			children, _ := node["Plans"].([]any)
			for _, child := range children {
				walk(child.(map[string]any))
			}
		}
		walk(nodes[0]["Plan"].(map[string]any))
		for i, table := range tables {
			*counts[i] = tableReads(t, tx, table) - before[i]
		}
		reading.entries = testutil.RowsRead(t, tx, tables[:3]...) - entries
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return reading
}
