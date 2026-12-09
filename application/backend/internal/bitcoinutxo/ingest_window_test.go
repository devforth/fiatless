package bitcoinutxo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"gorm.io/gorm"
)

// One confirmed transaction at the next position paying the owned address `outputs` times, as the writer stores it.
func (f *ingestFixture) storm(t *testing.T, txByte string, outputs int) int64 {
	t.Helper()
	_, position := f.transaction(t, txByte, "confirmed", map[string]string{"out:0": ownedAddress + "|0.00000330"})
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			address, amount, raw_amount, kind)
		SELECT gen_random_uuid(), effect.blockchain_id, effect.event_id, 'out:' || i, i, effect.chain_asset_id,
		       effect.address, effect.amount, effect.raw_amount, effect.kind
		  FROM chain_effects AS effect
		  JOIN chain_events AS event ON event.id = effect.event_id
		 CROSS JOIN generate_series(1, ?) AS i
		 WHERE effect.blockchain_id = ? AND effect.effect_key = 'out:0' AND event.tx_id = ?`,
		outputs-1, f.blockchainID, hashOf(txByte))
	return position
}

func ownedOutputs(count int) map[string]string {
	effects := make(map[string]string, count)
	for vout := range count {
		effects[fmt.Sprintf("out:%d", vout)] = ownedAddress + "|0.0001"
	}
	return effects
}

func (f *ingestFixture) boundedIngester(t *testing.T, maxEffects int64) *Ingester {
	t.Helper()
	ingester, err := NewIngester(f.db, f.blockchainID, &chaincfg.TestNet3Params,
		IngestConfig{MaxEffectsPerRun: maxEffects})
	if err != nil {
		t.Fatalf("build the ingester: %v", err)
	}
	return ingester
}

func (f *ingestFixture) runs(t *testing.T, ingester *Ingester, count int) []int {
	t.Helper()
	created := make([]int, 0, count)
	for run := range count {
		result, err := ingester.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("run %d: %v", run+1, err)
		}
		created = append(created, result.CoinsCreated)
	}
	return created
}

// w9 C3: a dust campaign's owned outputs inside one window, on a gateway with many deposit addresses. One statement
// per coin over a window bounded only by positions, each effect checked against every wallet, outlasted the run's
// deadline every time and rolled back, so no later coin or spend was ever applied.
func TestADustStormInsideOneWindowCommitsRunByRun(t *testing.T) {
	// About the most P2TR outputs one block holds.
	const blocks, perBlock, wallets = 6, 26_000, 30_000
	f := newIngestFixture(t)
	testutil.MustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		SELECT gen_random_uuid(), 'tb1qcustomer' || i, meta.id, i, 'm/84h/1h/0h/0/' || i
		  FROM wallet_meta AS meta CROSS JOIN generate_series(1, ?) AS i
		 WHERE meta.blockchain_id = ?`, wallets, f.blockchainID)
	var last int64
	for block := 1; block <= blocks; block++ {
		last = f.storm(t, fmt.Sprintf("b%d", block), perBlock)
	}
	testutil.MustExec(t, f.db, `
		INSERT INTO bitcoin_utxo_ingestion_cursors (blockchain_id) VALUES (?) ON CONFLICT DO NOTHING`, f.blockchainID)
	ingester := f.ingester(t)
	for run := 1; f.cursorNext(t) <= last; run++ {
		if run > blocks+1 {
			t.Fatalf("the storm is not drained after %d runs: the cursor is at %d", run-1, f.cursorNext(t))
		}
		// Production gives a run 60 s (app/chains bitcoinUTXOIngestTimeout); half of it leaves a slower host room.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		started := time.Now()
		result, err := ingester.RunOnce(ctx)
		cancel()
		if err != nil {
			t.Fatalf("run %d over the storm did not commit within %s: %v",
				run, time.Since(started).Round(time.Millisecond), err)
		}
		if result.CoinsCreated > perBlock {
			t.Fatalf("run %d created %d coins; past its effect bound a run takes one block at most",
				run, result.CoinsCreated)
		}
		t.Logf("run %d: %d coins in %s", run, result.CoinsCreated, time.Since(started).Round(time.Millisecond))
	}
	if got := f.coinCount(t); got != blocks*perBlock {
		t.Fatalf("coins = %d after the storm drained, want %d", got, blocks*perBlock)
	}
}

// Writes counts every INSERT into and UPDATE of bitcoin_utxos the handle sends.
func writesTo(t *testing.T, db *gorm.DB) *int {
	t.Helper()
	writes := new(int)
	observe := func(tx *gorm.DB) {
		statement := tx.Statement.SQL.String()
		if strings.Contains(statement, "INSERT INTO bitcoin_utxos ") || strings.Contains(statement, "UPDATE bitcoin_utxos ") {
			*writes++
		}
	}
	if err := db.Callback().Raw().After("gorm:raw").Register("test:count-raw-writes", observe); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Row().After("gorm:row").Register("test:count-row-writes", observe); err != nil {
		t.Fatal(err)
	}
	return writes
}

// One statement per coin is what let a storm outlast its run: coins are created, and spent, a batch at a time.
func TestARunWritesItsCoinsABatchAtATime(t *testing.T) {
	const outputs = 2_500
	f := newIngestFixture(t)
	f.storm(t, "c1", outputs)
	f.transaction(t, "c2", "confirmed", map[string]string{
		fmt.Sprintf("in:%s:0", hashOf("c1")): ownedAddress + "|-0.00000330",
	})
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			address, amount, raw_amount, kind)
		SELECT gen_random_uuid(), effect.blockchain_id, effect.event_id,
		       'in:' || ? || ':' || i, i, effect.chain_asset_id,
		       effect.address, effect.amount, effect.raw_amount, effect.kind
		  FROM chain_effects AS effect
		  JOIN chain_events AS event ON event.id = effect.event_id
		 CROSS JOIN generate_series(1, ?) AS i
		 WHERE effect.blockchain_id = ? AND event.tx_id = ?`,
		hashOf("c1"), outputs-1, f.blockchainID, hashOf("c2"))

	writes := writesTo(t, f.db)
	result, err := f.ingester(t).RunOnce(context.Background())
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if result.CoinsCreated != outputs || result.CoinsSpent != outputs {
		t.Fatalf("created %d and spent %d coins, want %d of each", result.CoinsCreated, result.CoinsSpent, outputs)
	}
	// Pinned apart from coinBatch, and never zero: an observer that sees no write would pass anything.
	if *writes == 0 || *writes > outputs/100 {
		t.Fatalf("the run created and spent %d coins in %d statements, want between 1 and %d",
			outputs, *writes, outputs/100)
	}
	if got := f.count(t, `SELECT count(*) FROM bitcoin_utxos
	                       WHERE blockchain_id = ? AND status = 'spent' AND spent_by_txid = '`+hashOf("c2")+`'`); got != outputs {
		t.Fatalf("%d coins name their spender, want %d", got, outputs)
	}
}

// Past the bound the window ends at a whole position; a lone position past it is taken whole. The first run loads
// exactly the bound, so the bound is inclusive.
func TestARunStopsAtItsEffectBound(t *testing.T) {
	f := newIngestFixture(t)
	f.transaction(t, "a1", "confirmed", ownedOutputs(2))
	f.transaction(t, "a2", "confirmed", ownedOutputs(1))
	f.transaction(t, "a3", "confirmed", ownedOutputs(5))
	f.transaction(t, "a4", "confirmed", ownedOutputs(1))

	got := f.runs(t, f.boundedIngester(t, 3), 4)
	if fmt.Sprint(got) != fmt.Sprint([]int{3, 5, 1, 0}) {
		t.Fatalf("coins created per run = %v, want [3 5 1 0]", got)
	}
	if coins := f.coinCount(t); coins != 9 {
		t.Fatalf("coins = %d, want 9", coins)
	}
}

// Imported history is replayed under the same bound.
func TestAReplayRunStopsAtItsEffectBound(t *testing.T) {
	f := newIngestFixture(t)
	ingester := f.boundedIngester(t, 3)
	f.at(t, 100, "aa", "confirmed", ownedOutputs(1))
	f.drain(t, ingester)

	f.at(t, 20, "b1", "confirmed", ownedOutputs(2))
	f.at(t, 21, "b2", "confirmed", ownedOutputs(1))
	f.at(t, 22, "b3", "confirmed", ownedOutputs(5))
	if err := ReplayFrom(f.db, f.blockchainID, 20); err != nil {
		t.Fatalf("register the replay: %v", err)
	}
	got := f.runs(t, ingester, 4)
	if fmt.Sprint(got) != fmt.Sprint([]int{3, 5, 0, 0}) {
		t.Fatalf("coins created per replay run = %v, want [3 5 0 0]", got)
	}
	if cursor := f.cursor(t); cursor.Replay != cursor.Next || f.coinCount(t) != 9 {
		t.Fatalf("cursor %+v with %d coins, want the replay caught up and 9 coins", cursor, f.coinCount(t))
	}
}

// A run its deadline cuts wrote nothing, names its window and the runbook, and the next run commits that window.
func TestACutRunNamesItsWindowAndTheNextRunCommitsIt(t *testing.T) {
	f := newIngestFixture(t)
	f.transaction(t, "aa", "confirmed", map[string]string{"out:0": ownedAddress + "|0.005"})
	ingester := f.ingester(t)
	if _, err := ingester.RunOnce(context.Background()); err != nil {
		t.Fatalf("materialise the coin: %v", err)
	}
	_, spentAt := f.transaction(t, "bb", "confirmed", map[string]string{
		fmt.Sprintf("in:%s:0", hashOf("aa")): ownedAddress + "|-0.005",
	})

	// Another session holds the coin, so the run's spend waits out the deadline.
	held := f.db.Begin()
	testutil.MustExec(t, held, `SELECT 1 FROM bitcoin_utxos WHERE blockchain_id = ? FOR UPDATE`, f.blockchainID)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_, err := ingester.RunOnce(ctx)
	cancel()
	held.Rollback()
	window := fmt.Sprintf("positions %d to %d", spentAt, spentAt)
	if !errors.Is(err, ErrRunCut) || !strings.Contains(err.Error(), window) ||
		!strings.Contains(err.Error(), fmt.Sprintf("%q in docs/runbooks/lane-backlog-alerts.md", runCutSection)) {
		t.Fatalf("a cut run answered %v; want %v naming %s and the runbook", err, ErrRunCut, window)
	}
	runbook, readErr := os.ReadFile("../../../frontend/docs-site/operate/alerts/lanes.md")
	if readErr != nil || !strings.Contains(string(runbook), "\n### "+runCutSection+"\n") {
		t.Fatalf("the runbook has no section %q (%v)", runCutSection, readErr)
	}

	// Another replica's run holds the cursor while the lane moves: a heartbeat, not a failed cycle. Once no run has
	// committed for the grace, whatever holds it is no run of ours, and the cut fails the cycle again.
	for _, tc := range []struct {
		name      string
		committed string
		contended bool
	}{
		{"a run committed a moment ago", "clock_timestamp()", true},
		{"no run committed within the grace", "clock_timestamp() - interval '6 minutes'", false},
	} {
		testutil.MustExec(t, f.db, `UPDATE bitcoin_utxo_ingestion_cursors SET last_run_at = `+tc.committed+`
			 WHERE blockchain_id = ?`, f.blockchainID)
		held = f.db.Begin()
		testutil.MustExec(t, held, `SELECT 1 FROM bitcoin_utxo_ingestion_cursors WHERE blockchain_id = ? FOR UPDATE`,
			f.blockchainID)
		ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
		_, err = ingester.RunOnce(ctx)
		cancel()
		held.Rollback()
		if contended := errors.Is(err, tasks.ErrContended); contended != tc.contended || errors.Is(err, ErrRunCut) ==
			tc.contended || !tc.contended && !strings.Contains(err.Error(), "before it chose its window") {
			t.Fatalf("%s: a run cut waiting for the cursor answered %v, want contended %t", tc.name, err, tc.contended)
		}
		if next := f.cursorNext(t); next != spentAt {
			t.Fatalf("%s: the cut run moved the cursor to %d, want it left at %d", tc.name, next, spentAt)
		}
	}

	result, err := ingester.RunOnce(context.Background())
	if err != nil || result.CoinsSpent != 1 {
		t.Fatalf("the next run spent %d coins (%v), want the one the cut run left", result.CoinsSpent, err)
	}
}
