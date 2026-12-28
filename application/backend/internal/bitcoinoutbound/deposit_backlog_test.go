package bitcoinoutbound

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// count coins at address paid by one transaction confirmed ago, ingested since ago.
func (f *outboundFixture) agedCoins(t *testing.T, address string, count int, sats int64, ago, ingestedAgo time.Duration) {
	t.Helper()
	creator := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
			effective_policy_id, effective_policy_version, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at)
		SELECT ?, blockchain_id, encode(sha256(?::text::bytea), 'hex'), inclusion_block_id, inclusion_position,
		       inclusion_block_hash, 'confirmed', effective_policy_id, effective_policy_version, 1, 1, 0, 100,
		       stamp.at, now(), false, stamp.at, now()
		  FROM chain_transactions, (SELECT now() - make_interval(secs => ?) AS at) AS stamp
		 WHERE id = ?`, creator, creator.String(), ago.Seconds(), f.chainTxID)
	mustExec(t, f.db, `
		INSERT INTO bitcoin_utxos (
			id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
			observed_block_id, observed_position, chain_transaction_id, status, created_at, updated_at)
		SELECT gen_random_uuid(), model.blockchain_id, encode(sha256(gen_random_uuid()::text::bytea), 'hex'), 0,
		       model.address, model.script_pubkey, ?, model.observed_block_id, model.observed_position, ?,
		       'available', now() - make_interval(secs => ?), now()
		  FROM (SELECT * FROM bitcoin_utxos WHERE blockchain_id = ? AND address = ? LIMIT 1) AS model,
		       generate_series(1, ?)`, sats, creator, ingestedAgo.Seconds(), f.blockchainID, address, count)
}

// A coin at address of a transaction a reorg reverted ago, ingested when it confirmed.
func (f *outboundFixture) revertedCoin(t *testing.T, address string, ago time.Duration) {
	t.Helper()
	creator := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, state, effective_policy_id, effective_policy_version,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
			confirmed_at, reverted_at, confirmation_calculated_at, scanner_stale, created_at, updated_at)
		SELECT ?, blockchain_id, encode(sha256(?::text::bytea), 'hex'), 'reverted', effective_policy_id,
		       effective_policy_version, 1, 0, 1, 0, stamp.at, stamp.at, now(), false, stamp.at, now()
		  FROM chain_transactions, (SELECT now() - make_interval(secs => ?) AS at) AS stamp
		 WHERE id = ?`, creator, creator.String(), ago.Seconds(), f.chainTxID)
	mustExec(t, f.db, `
		INSERT INTO bitcoin_utxos (
			id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
			observed_block_id, observed_position, chain_transaction_id, status, created_at, updated_at)
		SELECT gen_random_uuid(), blockchain_id, encode(sha256(?::text::bytea), 'hex'), 0, address,
		       script_pubkey, 400000, observed_block_id, observed_position, ?, 'available',
		       now() - make_interval(secs => ?), now()
		  FROM bitcoin_utxos WHERE blockchain_id = ? AND address = ? LIMIT 1`,
		creator.String()+"coin", creator, ago.Seconds(), f.blockchainID, address)
}

// The network's Bitcoin arm of fiatless_deposit_unswept_seconds, read as the metrics scrape reads it.
func (f *outboundFixture) depositBacklog(t *testing.T) (float64, bool) {
	t.Helper()
	var rows []struct {
		NetworkID string  `gorm:"column:network_id"`
		AssetID   string  `gorm:"column:asset_id"`
		Seconds   float64 `gorm:"column:seconds"`
	}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Raw(sqlfrag.BitcoinUnsweptDeposits).Scan(&rows).Error; err != nil {
			t.Fatalf("read the Bitcoin deposit backlog: %v", err)
		}
	})
	for _, row := range rows {
		if row.NetworkID == f.blockchainID.String() && row.AssetID == f.assetID.String() {
			return row.Seconds, true
		}
	}
	return 0, false
}

func (f *outboundFixture) requireBacklog(t *testing.T, want time.Duration) {
	t.Helper()
	got, found := f.depositBacklog(t)
	if want == 0 {
		if found {
			t.Fatalf("the deposit backlog reads %.0fs, want none", got)
		}
		return
	}
	if !found || got < want.Seconds()-60 || got > want.Seconds()+60 {
		t.Fatalf("the deposit backlog reads %.0fs (found %t), want about %.0fs", got, found, want.Seconds())
	}
}

// The runbook's listing of the coins the backlog counts, oldest first.
func (f *outboundFixture) runbookBacklog(t *testing.T) []string {
	t.Helper()
	runbook, err := os.ReadFile("../../../frontend/docs-site/operate/alerts/sweeps.md")
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(runbook), "-- The Bitcoin deposit coins no consolidation took")
	if start < 0 {
		t.Fatal("the runbook lists no Bitcoin deposit coins")
	}
	query, _, _ := strings.Cut(string(runbook)[start:], "```")
	var rows []struct {
		TxID string `gorm:"column:txid"`
	}
	if err := f.db.Raw(strings.Replace(query, "'<network id>'", "'"+f.blockchainID.String()+"'", 1)).
		Scan(&rows).Error; err != nil {
		t.Fatalf("the runbook's query: %v", err)
	}
	txids := make([]string, 0, len(rows))
	for _, row := range rows {
		txids = append(txids, row.TxID)
	}
	return txids
}

// DepositsNotSwept counts Bitcoin: a deposit coin no consolidation took ages from its confirmation, unless a run
// begun since it arrived signed with room and so left it out on purpose.
func TestTheDepositBacklogCountsBitcoinCoinsNoConsolidationTook(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("a network whose lane never opened a run reports nothing", func(t *testing.T) {
		f := newOutboundFixture(t)
		_, address := f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
		f.agedCoins(t, address, 1, 400_000, 3*time.Hour, 3*time.Hour)
		f.requireBacklog(t, 0)
	})

	t.Run("a coin no run took is owed from its confirmation; the treasury's coins and old ones are not", func(t *testing.T) {
		f := newOutboundFixture(t)
		_, address := f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
		f.agedCoins(t, address, 1, 400_000, 3*time.Hour, 3*time.Hour)
		f.agedCoins(t, address, 1, 400_000, 8*24*time.Hour, 8*24*time.Hour)
		f.fund(t, strings.Repeat("c3", 32), 0, 900_000)
		f.agedCoins(t, f.treasury, 1, 900_000, 5*time.Hour, 5*time.Hour)
		// A coin whose transaction a reorg reverted is no deposit: no run ever takes it.
		f.revertedCoin(t, address, 6*time.Hour)
		if err := f.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}).
			OpenSweep(ctx, f.sweepNetwork(), f.sweepSettings()); err != nil {
			t.Fatalf("open a run: %v", err)
		}
		f.requireBacklog(t, 3*time.Hour)
		owed := f.runbookBacklog(t)
		if oldest := f.scalar(t, `SELECT coin.txid FROM bitcoin_utxos AS coin
			 JOIN chain_transactions AS creator ON creator.id = coin.chain_transaction_id
			WHERE coin.address = ? AND coin.created_at > now() - interval '7 days' AND creator.state = 'confirmed'
			ORDER BY creator.confirmed_at LIMIT 1`, address); len(owed) != 2 || owed[0] != oldest {
			t.Fatalf("the runbook lists %v, want the two deposit coins of the week, %s first", owed, oldest)
		}
	})

	t.Run("a held payment's address owes nothing until the release, which its age counts from", func(t *testing.T) {
		f := newOutboundFixture(t)
		_, address := f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
		f.agedCoins(t, address, 1, 400_000, 72*time.Hour, 72*time.Hour)
		if err := f.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}).
			OpenSweep(ctx, f.sweepNetwork(), f.sweepSettings()); err != nil {
			t.Fatalf("open a run: %v", err)
		}
		f.requireBacklog(t, 72*time.Hour)
		mustExec(t, f.db, `
			INSERT INTO payment_holds (blockchain_id, chain_transaction_id, deposit_wallet_id, chain_asset_id, amount)
			SELECT coin.blockchain_id, coin.chain_transaction_id, deposit.id, ?, 0.004
			  FROM bitcoin_utxos AS coin JOIN deposit_wallets AS deposit ON deposit.address = coin.address
			 WHERE coin.address = ? ORDER BY coin.created_at LIMIT 1`, f.assetID, address)
		f.requireBacklog(t, 0)
		if owed := f.runbookBacklog(t); len(owed) != 0 {
			t.Fatalf("the runbook lists %v at the held payment's address, want nothing", owed)
		}
		mustExec(t, f.db, `UPDATE payment_holds SET status = 'released', answered_at = now() - interval '2 hours'`)
		f.requireBacklog(t, 2*time.Hour)
		if owed := f.runbookBacklog(t); len(owed) != 2 {
			t.Fatalf("after the release the runbook lists %v, want both coins", owed)
		}
	})

	// The run left those coins because of the hold, not on purpose; one begun since the release did.
	t.Run("a run with room begun while an address was held does not vouch for its coins", func(t *testing.T) {
		f := newOutboundFixture(t)
		coin, address := f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
		f.agedCoins(t, address, 1, 400_000, 72*time.Hour, 72*time.Hour)
		mustExec(t, f.db, `UPDATE bitcoin_utxos SET created_at = now() - interval '72 hours' WHERE id = ?`, coin)
		f.fundDeposit(t, 22, strings.Repeat("b2", 32), 0, 600_000)
		f.holdCoin(t, coin)
		f.sweepCycles(t, f.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}), 1)
		begun := func(ago string) {
			testutil.WithTriggersDisabled(t, f.db, "bitcoin_sweep_runs", func(tx *gorm.DB) {
				mustExec(t, tx, `UPDATE bitcoin_sweep_runs SET created_at = now() - ?::interval`, ago)
			})
		}
		begun("24 hours")
		mustExec(t, f.db, `UPDATE payment_holds SET status = 'released', answered_at = now() - interval '8 hours'`)
		f.requireBacklog(t, 8*time.Hour)
		if owed := f.runbookBacklog(t); len(owed) != 2 {
			t.Fatalf("the runbook lists %v, want both coins the held address kept", owed)
		}
		begun("7 hours")
		f.requireBacklog(t, 0)
	})

	t.Run("a run with room begun since left the dust it did not take on purpose", func(t *testing.T) {
		f := newOutboundFixture(t)
		_, address := f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
		f.agedCoins(t, address, 3, 300, 3*time.Hour, 3*time.Hour)
		f.sweepCycles(t, f.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 20}), 1)
		if got := f.scalar(t, `SELECT input_count::text FROM bitcoin_sweep_intents WHERE blockchain_id = ?`,
			f.blockchainID); got != "1" {
			t.Fatalf("premise: the run took %s coins, want the real one only", got)
		}
		f.requireBacklog(t, 0)
		// A deposit ingested after the run is owed until a run takes it.
		f.agedCoins(t, address, 1, 400_000, 10*time.Minute, 0)
		f.requireBacklog(t, 10*time.Minute)
	})

	t.Run("a run that took a full transaction leaves the rest owed", func(t *testing.T) {
		f := newOutboundFixture(t)
		// Larger than the aged coins, so a full run always takes it and an aged coin is the one left owed.
		_, address := f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 60_000)
		f.agedCoins(t, address, 200, 50_000, 3*time.Hour, 3*time.Hour)
		f.sweepCycles(t, f.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 2}), 1)
		if got := f.scalar(t, `SELECT input_count::text FROM bitcoin_sweep_intents WHERE blockchain_id = ?`,
			f.blockchainID); got != "200" {
			t.Fatalf("premise: the run took %s coins, want a full 200", got)
		}
		f.requireBacklog(t, 3*time.Hour)
	})
}

// Attacker-sized: a dust storm of 156,000 coins at a deposit address, on the statistics from before it, read with no
// run able to vouch for any of them and then with one that left them all. Either fits well inside the 3 s scrape.
func TestTheDepositBacklogFitsTheScrapeUnderADustStorm(t *testing.T) {
	testutil.Budget(t)
	f := newOutboundFixture(t)
	_, address := f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
	// Statistics of the network before the storm and its history: they say every table here is tiny.
	mustExec(t, f.db, `ANALYZE`)
	f.agedCoins(t, address, 156_000, 300, time.Hour, time.Hour)
	// A network's history of confirmed transactions, which a coin's creator must be found among by key.
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
			effective_policy_id, effective_policy_version, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at)
		SELECT gen_random_uuid(), blockchain_id, encode(sha256(i::text::bytea), 'hex'), inclusion_block_id,
		       inclusion_position, inclusion_block_hash, 'confirmed', effective_policy_id, effective_policy_version,
		       1, 1, 0, 100, now(), now(), false, now(), now()
		  FROM chain_transactions, generate_series(1, 2000) AS i WHERE id = ?`, f.chainTxID)
	// The shop released a payment of each at the address, before the dust: read for every coin they took 2.4 s.
	testutil.WithTriggersDisabled(t, f.db, "payment_holds", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO payment_holds (
				blockchain_id, chain_transaction_id, deposit_wallet_id, chain_asset_id, amount, status, answered_at)
			SELECT paid.blockchain_id, paid.id, deposit.id, ?, 0.000003, 'released', now() - interval '2 hours'
			  FROM chain_transactions AS paid, deposit_wallets AS deposit WHERE deposit.address = ?`, f.assetID, address)
	})
	worker := f.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 20})
	if err := worker.OpenSweep(context.Background(), f.sweepNetwork(), f.sweepSettings()); err != nil {
		t.Fatalf("open a run: %v", err)
	}
	for _, phase := range []struct {
		name string
		want time.Duration
	}{{"no run vouches for the dust", time.Hour}, {"a run with room left it", 0}} {
		if phase.want == 0 {
			if err := worker.SweepNext(context.Background(), f.sweepSettings()); err != nil {
				t.Fatalf("run the sweep: %v", err)
			}
		}
		started := time.Now()
		f.requireBacklog(t, phase.want)
		elapsed := time.Since(started)
		t.Logf("%s: the Bitcoin arm read 156,000 dust coins in %s", phase.name, elapsed)
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("%s: the Bitcoin arm took %s of the scrape's 3 s", phase.name, elapsed)
		}
		started = time.Now()
		if listed := len(f.runbookBacklog(t)); listed != 50 {
			t.Fatalf("%s: the runbook listed %d coins, want its 50", phase.name, listed)
		}
		t.Logf("%s: the runbook's listing took %s", phase.name, time.Since(started))
		if elapsed = time.Since(started); elapsed > 1500*time.Millisecond {
			t.Fatalf("%s: the runbook's listing took %s", phase.name, elapsed)
		}
	}
	// Whatever plan the statistics choose, a coin's creator and a held payment are read by key, never every confirmed
	// transaction.
	var plan string
	if err := f.db.Raw(`EXPLAIN (FORMAT JSON) ` + sqlfrag.BitcoinUnsweptDeposits).Row().Scan(&plan); err != nil {
		t.Fatalf("plan the Bitcoin arm: %v", err)
	}
	var nodes []map[string]any
	if err := json.Unmarshal([]byte(plan), &nodes); err != nil {
		t.Fatal(err)
	}
	reads := 0
	var walk func(node map[string]any)
	walk = func(node map[string]any) {
		if node["Relation Name"] == "chain_transactions" {
			key := "id = coin.chain_transaction_id"
			if alias, _ := node["Alias"].(string); strings.HasPrefix(alias, "payment") {
				key = ".chain_transaction_id"
			} else {
				reads++
			}
			if cond, _ := node["Index Cond"].(string); !strings.Contains(cond, key) {
				t.Errorf("the Bitcoin arm reads chain_transactions by %q, not by key:\n%s", cond, plan)
			}
		}
		children, _ := node["Plans"].([]any)
		for _, child := range children {
			walk(child.(map[string]any))
		}
	}
	walk(nodes[0]["Plan"].(map[string]any))
	if reads != 1 {
		t.Fatalf("the Bitcoin arm reads chain_transactions %d times, want once:\n%s", reads, plan)
	}
}
