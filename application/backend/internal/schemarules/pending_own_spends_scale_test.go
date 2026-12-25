package schemarules

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/wallets/core"
)

// Five times the pending airdrops of TestTheConsoleAndTheMerchantAPIListTwentyAirdropsInsideTheirWaits, each with the
// verdicts its batch stored: every console payments read answers inside the console's 60 s, a payment's and a customer's
// in 1 s, and none reads an effect, on statistics from before the airdrops and on none.
func TestTheConsoleListsAHundredPendingAirdropsInsideItsWaits(t *testing.T) {
	testutil.Budget(t)
	testutil.StartOwnPostgres(t)
	const customers, settled, pending, history = 10000, 20, 100, 500000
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

// The network's wallet manager as a chain composes it, each address after the treasury one no payment names.
func (f *paymentFixture) walletManager(t *testing.T) *core.Manager[uint32] {
	t.Helper()
	manager := core.New(core.Driver[uint32]{
		Repos: repositories.NewRepositories(f.db), BlockchainID: f.blockchainID,
		DerivationPath: func(index uint32) string { return fmt.Sprintf("m/44h/0h/0h/0/%d", index) },
		Derive:         func(index uint32) (uint32, error) { return index, nil },
		AddressOf: func(index uint32) string {
			if index == 0 {
				return f.walletAddress
			}
			return fmt.Sprintf("TVerdictScaleFresh%016d", index)
		},
	})
	if err := manager.Init(); err != nil {
		t.Fatal(err)
	}
	// The fixture's own deposit address took index 1.
	mustExec(t, f.db, `UPDATE wallet_meta SET last_index = 1 WHERE blockchain_id = ?`, f.blockchainID)
	return manager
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
// store a pending payment's verdict or change what it was judged from read about the transactions they name: a 1,000-row
// statement of effects, of orphaned events, of a rewind and of a judgement, a confirmation, and an address issued. On
// five statistics states, six times each, so a session's generic plans are read too. Then the console reads a payment's
// verdict by key, and judges from effects only the pending payments with none.
func TestEachVerdictStatementReadsOnlyTheTransactionsItNamesBesideSeventyFiveThousandPending(t *testing.T) {
	testutil.Budget(t)
	f := seedPaymentFixture(t, "tron", "2b6653dc", "TVerdictScaleTreasury000000000001", "TVerdictScaleDeposit00000000000001")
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
		judgePending(t, f.db, pending[start:start+1000]...)
	}
	var settled uuid.UUID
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
	manager := f.walletManager(t)
	effects := 0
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
		// A customer's payments page, as the console's Customer page reads it: of the payments it lists, only a reverted
		// one and a pending one with no verdict are judged from their effects.
		var listedEffects, unjudgedEffects int64
		var page []string
		if err := console.Transaction(func(tx *gorm.DB) error {
			before := testutil.RowsRead(t, tx, "chain_effects")
			if err := tx.Raw(`SELECT id FROM customer_payments WHERE deposit_wallet_id = ? AND blockchain_id IN (?)
			                   ORDER BY event_time desc LIMIT 20 OFFSET 0`, f.depositID, f.blockchainID).
				Scan(&page).Error; err != nil {
				return err
			}
			listedEffects = testutil.RowsRead(t, tx, "chain_effects") - before
			return nil
		}); err != nil {
			t.Fatalf("%s: a customer's payments page: %v", state.label, err)
		}
		if err := f.db.Raw(`
			SELECT count(*) FROM chain_transactions AS payment
			  JOIN chain_events AS event ON event.chain_transaction_id = payment.id
			  JOIN chain_effects AS effect ON effect.event_id = event.id
			 WHERE payment.id IN (SELECT split_part(listed, ':', 3)::uuid FROM unnest(?::text[]) AS listed)
			   AND (payment.state = 'reverted' OR NOT EXISTS (
			       SELECT 1 FROM own_spend_verdicts AS stored WHERE stored.chain_transaction_id = payment.id))`,
			"{"+strings.Join(page, ",")+"}").Row().Scan(&unjudgedEffects); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: a customer's payments page of %d read %d effects, %d of them on listed payments no verdict is read of",
			state.label, len(page), listedEffects, unjudgedEffects)
		if len(page) != 20 || listedEffects > 8*unjudgedEffects+10 {
			t.Errorf("%s: a customer's payments page of %d read %d effects, past eight for each of the %d on listed "+
				"payments no verdict is read of", state.label, len(page), listedEffects, unjudgedEffects)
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
		// Each table at most so many rows and index entries per transaction named: one reader of each, the triggers beside
		// the judgement; never the 75,000 pending, nor the asset's every effect.
		perNamed := map[string]int64{"chain_transactions": 6, "chain_events": 12, "chain_effects": 12,
			"own_spend_verdicts": 8}
		measureRun := func(name string, named int64, run func(tx *gorm.DB) error) {
			read := map[string]int64{}
			var took time.Duration
			if err := runtime.Transaction(func(tx *gorm.DB) error {
				for table := range perNamed {
					read[table] = -testutil.RowsRead(t, tx, table)
				}
				started := time.Now()
				if err := run(tx); err != nil {
					return err
				}
				took = time.Since(started)
				for table := range perNamed {
					read[table] += testutil.RowsRead(t, tx, table)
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
			// An index searched whole by a column it does not lead with returns few entries, so the counts miss it; its
			// time does not.
			if took > 30*time.Second {
				t.Errorf("%s: %s took %s, past 30 s", state.label, name, took.Round(time.Millisecond))
			}
		}
		measure := func(name string, named int64, statement string, args ...any) {
			measureRun(name, named, func(tx *gorm.DB) error { return tx.Exec(statement, args...).Error })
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
			measure("a judgement of a thousand", 1000, sqlfrag.JudgePendingOwnSpends, ids(reuse(), false))
			measure("a confirmation", 1, `
				UPDATE chain_transactions
				   SET state = 'confirmed', inclusion_position = 100, required_position = 101,
				       current_confirmation_count = 2, remaining_confirmation_count = 0, progress_percent = 100,
				       confirmed_at = now()
				 WHERE id = ANY (?::uuid[])`, ids(take(1), false))
			measureRun("an address issued", 0, func(tx *gorm.DB) error {
				_, err := manager.CreateWallet(t.Context(), tx, uuid.New())
				return err
			})
		}
		_ = pool.Close()
		// A payment by key as the console reads it, pending or settled: its verdict by key, beside every other's.
		for _, read := range []struct {
			name    string
			payment uuid.UUID
		}{{"a pending payment", pending[len(pending)-1]}, {"a settled payment", settled}} {
			var effectsRead, verdictsRead int64
			listed := 0
			if err := console.Transaction(func(tx *gorm.DB) error {
				effectsBefore := testutil.RowsRead(t, tx, "chain_effects")
				verdictsBefore := testutil.RowsRead(t, tx, "own_spend_verdicts")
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
				effectsRead = testutil.RowsRead(t, tx, "chain_effects") - effectsBefore
				verdictsRead = testutil.RowsRead(t, tx, "own_spend_verdicts") - verdictsBefore
				return nil
			}); err != nil {
				t.Fatalf("%s: %s: %v", state.label, read.name, err)
			}
			t.Logf("%s: %s listed %d, reading %d effects and %d verdicts", state.label, read.name, listed, effectsRead,
				verdictsRead)
			if listed != 1 || effectsRead != 0 || verdictsRead > 5 {
				t.Errorf("%s: %s listed %d reading %d effects and %d verdicts, want once reading none and a few",
					state.label, read.name, listed, effectsRead, verdictsRead)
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
