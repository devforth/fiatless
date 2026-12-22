package schemarules

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Ten times the pending airdrops of TestTheConsoleAndTheMerchantAPIListTwentyAirdropsInsideTheirWaits, each with the
// verdicts its batch kept: every console payments read answers inside the console's 60 s, a payment's and a customer's
// in 1 s, and none reads an effect, on statistics from before the airdrops and on none.
func TestTheConsoleListsTwoHundredPendingAirdropsInsideItsWaits(t *testing.T) {
	testutil.Budget(t)
	// 6.4 million rows: a server of its own on disk, never a server's memory.
	testutil.StartOwnDiskPostgres(t)
	const customers, settled, pending, history = 10000, 20, 200, 1000000
	f, payment, pendingPayment, deposit := seedAirdrops(t, customers, settled, pending, history)
	// On no statistics the closing kept-row checks pair every credit with every confirmed transaction of the network.
	t.Cleanup(func() { mustExec(t, f.db, `ANALYZE`) })
	for _, state := range []struct{ label, sql string }{
		{"statistics from before the airdrops", ""}, {"no statistics", clearStatistics},
	} {
		if state.sql != "" {
			mustExec(t, f.db, state.sql)
		}
		listsInsideTheirWaits(t, f, state.label, payment, pendingPayment, deposit, customers, settled, pending, true)
		if t.Failed() {
			t.FailNow()
		}
	}
}

// count transactions in state, each with one event of the stranger's debit and the customer's credit, written in three
// statements as a batch writes them.
func (f *paymentFixture) bulkPayments(t *testing.T, state, prefix string, count int) {
	t.Helper()
	template := f.effect(t, state, "observed", "provisional", "balance_delta", airdropStranger, "-1")
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (id, blockchain_id, tx_hash, inclusion_position, state, effective_policy_id,
		    effective_policy_version, required_confirmation_count, current_confirmation_count,
		    remaining_confirmation_count, progress_percent, required_position, confirmed_at,
		    confirmation_calculated_at, scanner_stale, sender_address)
		SELECT gen_random_uuid(), blockchain_id, ? || n, inclusion_position, state, effective_policy_id,
		       effective_policy_version, required_confirmation_count, current_confirmation_count,
		       remaining_confirmation_count, progress_percent, required_position,
		       CASE WHEN state = 'confirmed' THEN now() END, now(), false, ?
		  FROM chain_transactions, generate_series(1, ?) AS n WHERE id = ?`,
		prefix, airdropStranger, count, template.transactionID)
	mustExec(t, f.db, `
		INSERT INTO chain_events (id, blockchain_id, chain_transaction_id, event_key, tx_id, event_kind, source, status,
		    finality, allowlist_revision, event_time)
		SELECT gen_random_uuid(), source.blockchain_id, payment.id, payment.tx_hash, payment.tx_hash, source.event_kind,
		       source.source, source.status, source.finality, source.allowlist_revision, source.event_time
		  FROM chain_transactions AS payment, chain_events AS source
		 WHERE payment.blockchain_id = ? AND payment.tx_hash LIKE ? AND source.id = ?`,
		f.blockchainID, prefix+"%", template.eventID)
	mustExec(t, f.db, `
		INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount,
		    raw_amount, kind)
		SELECT gen_random_uuid(), event.blockchain_id, event.id, side.index::text, side.index, ?,
		       CASE WHEN side.index = 0 THEN ? ELSE ? END, side.amount, side.amount::text, 'balance_delta'
		  FROM chain_events AS event CROSS JOIN (VALUES (0, -1), (1, 1)) AS side (index, amount)
		 WHERE event.blockchain_id = ? AND event.event_key LIKE ?`,
		f.assetID, airdropStranger, f.depositAddress, f.blockchainID, prefix+"%")
}

// Beside 75,000 pending transactions no statistics have seen, a protocol-maximum block's worth, the statements that
// change what a kept verdict was judged from, and the keep itself, read about the transactions they name: a 1,000-row
// statement of effects, of orphaned events, of a rewind and of a keep, a confirmation, and wallets at fresh addresses,
// one and a thousand. On five statistics states, six times each, so a session's generic plans are read too. Then the
// console reads a payment's verdict by key, and judges from effects only the pending payments with none kept.
func TestEachVerdictStatementReadsOnlyTheTransactionsItNamesBesideSeventyFiveThousandPending(t *testing.T) {
	testutil.Budget(t)
	f := seedPaymentFixture(t, "tron", "2b6653dc", "TVerdictScaleTreasury000000000001", "TVerdictScaleDeposit00000000000001")
	// Autovacuum would analyze the block before the first state reads it.
	for _, table := range []string{"chain_transactions", "chain_events", "chain_effects", "pending_own_spend_verdicts"} {
		mustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	f.bulkPayments(t, "confirmed", "settled:", 100000)
	// As each confirmation stores them.
	mustExec(t, f.db, sqlfrag.JudgeOwnSpends("payment.tx_hash LIKE 'settled:%'"))
	// Statistics from before the block: almost nothing pending.
	mustExec(t, f.db, `VACUUM ANALYZE`)
	f.bulkPayments(t, "detected", "pending:", 75000)
	var pending []uuid.UUID
	if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE tx_hash LIKE 'pending:%' ORDER BY tx_hash`).
		Scan(&pending).Error; err != nil || len(pending) != 75000 {
		t.Fatalf("seeded %d pending transactions (%v), want 75,000", len(pending), err)
	}
	for start := 0; start < len(pending); start += 1000 {
		keepPending(t, f.db, pending[start:start+1000]...)
	}
	var meta, settled uuid.UUID
	if err := f.db.Raw(`SELECT meta_id FROM wallets WHERE id = ?`, f.walletID).Row().Scan(&meta); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE tx_hash = 'settled:1'`).Row().Scan(&settled); err != nil {
		t.Fatal(err)
	}
	// Each transaction's one event, so a statement names its rows by key as the writer and the rewind do: by another
	// column, the statement's own read of the events is what no statistics price.
	var events []struct {
		Transaction uuid.UUID `gorm:"column:chain_transaction_id"`
		ID          uuid.UUID `gorm:"column:id"`
	}
	if err := f.db.Raw(`SELECT chain_transaction_id, id FROM chain_events WHERE event_key LIKE 'pending:%'`).
		Scan(&events).Error; err != nil {
		t.Fatal(err)
	}
	eventOf := map[uuid.UUID]uuid.UUID{}
	for _, event := range events {
		eventOf[event.Transaction] = event.ID
	}
	// A statement that leaves its transactions pending takes the next thousand of the first 10,000 round and round; one
	// that confirms, reverts or orphans takes its own from the rest.
	reused, next := 0, 10000
	ids := func(from []uuid.UUID, event bool) string {
		text := make([]string, len(from))
		for index, id := range from {
			if event {
				id = eventOf[id]
			}
			text[index] = id.String()
		}
		return "{" + strings.Join(text, ",") + "}"
	}
	reuse := func() []uuid.UUID {
		reused = (reused + 1000) % 10000
		return pending[reused : reused+1000]
	}
	take := func(count int) []uuid.UUID {
		next += count
		return pending[next-count : next]
	}
	wallets, effects := 0, 0
	for _, state := range []struct{ label, sql, analyze string }{
		{"statistics from before the block", "", ""},
		{"no statistics but the transactions'", clearStatistics, "chain_transactions"},
		{"no statistics but the effects'", clearStatistics, "chain_effects"},
		{"no statistics", clearStatistics, ""},
		{"fresh statistics", "VACUUM ANALYZE", ""},
	} {
		if state.sql != "" {
			mustExec(t, f.db, state.sql)
		}
		if state.analyze != "" {
			mustExec(t, f.db, `ANALYZE `+state.analyze)
		}
		// The console's session for the state.
		console, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, f.db, testutil.PostgresAdminRole)),
			&gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		// A customer's payments page, as the console's Customer page reads it: only a pending payment with none kept
		// is judged from its effects.
		var unkept, listedEffects int64
		if err := f.db.Raw(`
			SELECT count(*) FROM chain_transactions AS payment
			  JOIN chain_events AS event ON event.chain_transaction_id = payment.id
			  JOIN chain_effects AS effect ON effect.event_id = event.id
			 WHERE payment.state IN ('detected', 'confirming') AND NOT EXISTS (
			       SELECT 1 FROM pending_own_spend_verdicts AS kept WHERE kept.chain_transaction_id = payment.id)`).
			Row().Scan(&unkept); err != nil {
			t.Fatal(err)
		}
		if err := console.Transaction(func(tx *gorm.DB) error {
			before := effectReads(t, tx)
			var page []string
			if err := tx.Raw(`SELECT id FROM customer_payments WHERE deposit_wallet_id = ? AND blockchain_id IN (?)
			                   ORDER BY event_time desc LIMIT 20 OFFSET 0`, f.depositID, f.blockchainID).
				Scan(&page).Error; err != nil {
				return err
			}
			listedEffects = effectReads(t, tx) - before
			return nil
		}); err != nil {
			t.Fatalf("%s: a customer's payments page: %v", state.label, err)
		}
		t.Logf("%s: a customer's payments page read %d effects, %d of them on pending payments with none kept",
			state.label, listedEffects, unkept)
		if listedEffects > 4*unkept+10 {
			t.Errorf("%s: a customer's payments page read %d effects, past four for each of the %d on pending payments "+
				"with none kept", state.label, listedEffects, unkept)
		}
		// One session a state, as the runtime: its plans are made on these statistics.
		runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, f.db, testutil.PostgresRuntimeRole)),
			&gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		pool, err := runtime.DB()
		if err != nil {
			t.Fatal(err)
		}
		pool.SetMaxOpenConns(1)
		// Each table at most so many reads per transaction named: one reader of each, the triggers before these
		// beside the forgets and the keep; never the 75,000 pending, nor the asset's every effect.
		perNamed := map[string]int64{"chain_transactions": 3, "chain_events": 6, "chain_effects": 6,
			"pending_own_spend_verdicts": 3}
		measure := func(name string, named int64, statement string, args ...any) {
			read := map[string]int64{}
			var took time.Duration
			if err := runtime.Transaction(func(tx *gorm.DB) error {
				for table := range perNamed {
					read[table] = -tableReads(t, tx, table)
				}
				started := time.Now()
				if err := tx.Exec(statement, args...).Error; err != nil {
					return err
				}
				took = time.Since(started)
				for table := range perNamed {
					read[table] += tableReads(t, tx, table)
				}
				return nil
			}); err != nil {
				t.Fatalf("%s: %s: %v", state.label, name, err)
			}
			t.Logf("%s: %s read %v for %d named in %s", state.label, name, read, named, took.Round(time.Millisecond))
			for table, most := range perNamed {
				if read[table] > most*named+10 {
					t.Errorf("%s: %s read %d of %s, past %d per transaction it names (%d)", state.label, name,
						read[table], table, most, named)
				}
			}
			// An index read whole fetches no table row, so the counts miss it; its time does not.
			if took > 30*time.Second {
				t.Errorf("%s: %s took %s, past 30 s", state.label, name, took.Round(time.Millisecond))
			}
		}
		for range 6 {
			effects++
			measure("a thousand effects", 1000, `
				INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address,
				    amount, raw_amount, kind)
				SELECT gen_random_uuid(), event.blockchain_id, event.id, 'more:' || ?, 10 + ?, ?, ?, -1, '-1',
				       'balance_delta'
				  FROM chain_events AS event WHERE event.id = ANY (?::uuid[])`,
				fmt.Sprint(effects), effects, f.assetID, airdropStranger, ids(reuse(), true))
			measure("a thousand events orphaned", 1000, `
				UPDATE chain_events SET status = 'orphaned' WHERE id = ANY (?::uuid[])`, ids(take(1000), true))
			measure("a rewind of a thousand", 1000, `
				UPDATE chain_transactions SET state = 'reverted', reverted_at = now(), scanner_stale = true
				 WHERE id = ANY (?::uuid[])`, ids(take(1000), false))
			kept := ids(reuse(), false)
			mustExec(t, f.db, `DELETE FROM pending_own_spend_verdicts WHERE chain_transaction_id = ANY (?::uuid[])`, kept)
			measure("a keep of a thousand", 1000, sqlfrag.KeepPendingOwnSpends, kept)
			measure("a confirmation", 1, `
				UPDATE chain_transactions
				   SET state = 'confirmed', inclusion_position = 100, required_position = 101,
				       current_confirmation_count = 2, remaining_confirmation_count = 0, progress_percent = 100,
				       confirmed_at = now()
				 WHERE id = ANY (?::uuid[])`, ids(take(1), false))
			for _, count := range []int{1, 1000} {
				measure(fmt.Sprintf("%d wallets at fresh addresses", count), 0, `
					INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
					SELECT gen_random_uuid(), 'TVerdictScaleFresh' || lpad((? + n)::text, 16, '0'), ?, 100 + ? + n,
					       'm/44h/195h/0h/0/' || (100 + ? + n)
					  FROM generate_series(1, ?) AS n`, wallets, meta, wallets, wallets, count)
				wallets += count
			}
		}
		_ = pool.Close()
		// A payment by key as the console reads it, pending and kept or settled: its verdict by key, beside every
		// pending transaction's kept row.
		for _, read := range []struct {
			name    string
			payment uuid.UUID
		}{{"a pending payment", pending[len(pending)-1]}, {"a settled payment", settled}} {
			var effectsRead, keptRead int64
			listed := 0
			if err := console.Transaction(func(tx *gorm.DB) error {
				effectsBefore, keptBefore := effectReads(t, tx), tableReads(t, tx, "pending_own_spend_verdicts")
				rows, err := tx.Raw(`SELECT id FROM customer_payments WHERE id = ? AND blockchain_id IN (?)
				                      AND chain_asset_id = ? AND chain_transaction_id = ? LIMIT 1 OFFSET 0`,
					f.depositWalletID.String()+":"+f.assetID.String()+":"+read.payment.String(), f.blockchainID,
					f.assetID, read.payment).Rows()
				if err != nil {
					return err
				}
				for rows.Next() {
					listed++
				}
				if err := rows.Close(); err != nil {
					return err
				}
				effectsRead = effectReads(t, tx) - effectsBefore
				keptRead = tableReads(t, tx, "pending_own_spend_verdicts") - keptBefore
				return nil
			}); err != nil {
				t.Fatalf("%s: %s: %v", state.label, read.name, err)
			}
			t.Logf("%s: %s listed %d, reading %d effects and %d kept rows", state.label, read.name, listed,
				effectsRead, keptRead)
			if listed != 1 || effectsRead != 0 || keptRead > 5 {
				t.Errorf("%s: %s listed %d reading %d effects and %d kept rows, want once reading none and a few",
					state.label, read.name, listed, effectsRead, keptRead)
			}
		}
		if plain, err := console.DB(); err == nil {
			_ = plain.Close()
		}
		if t.Failed() {
			t.FailNow()
		}
	}
}
