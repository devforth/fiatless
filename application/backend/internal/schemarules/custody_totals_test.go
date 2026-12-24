package schemarules

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The custody totals' checks and repair, as the runbook prints them.
func custodyTotalsDrift(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var drifted []string
	for _, check := range []string{"-- Addresses whose kept custody", "-- Treasuries whose kept count",
		"-- Movements whose kept row"} {
		var rows []map[string]any
		if err := db.Raw(runbookLedgerSQL(t, check)).Scan(&rows).Error; err != nil {
			t.Fatalf("the runbook's check %q: %v", check, err)
		}
		for _, row := range rows {
			drifted = append(drifted, fmt.Sprintf("%s %v", check, row))
		}
	}
	return drifted
}

func requireNoCustodyDrift(t *testing.T, db *gorm.DB, when string) {
	t.Helper()
	if drifted := custodyTotalsDrift(t, db); len(drifted) != 0 {
		t.Fatalf("%s: the runbook's checks list %v", when, drifted)
	}
}

// One transaction in the block at position with an event in status and finality, and an effect of amount at address.
func (f *ledgerFixture) movement(
	t *testing.T, db *gorm.DB, address, amount, status, finality string, position int64,
) (eventID, effectID uuid.UUID) {
	t.Helper()
	f.seq++
	txID, eventID, effectID := uuid.New(), uuid.New(), uuid.New()
	hash := fmt.Sprintf("%064x", 0x7074a1+f.seq)
	// Rolled back below the status trim, a transaction still names its confirmation mode.
	modeColumn, modeValue := "", ""
	if f.raw {
		modeColumn, modeValue = ", confirmation_mode", ", 'count'"
	}
	mustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_position, state, effective_policy_id, effective_policy_version,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
			progress_percent, required_position, confirmation_calculated_at, scanner_stale`+modeColumn+`)
		VALUES (?, ?, ?, ?, 'confirming', ?, ?, 2, 1, 1, 50, ?, now(), false`+modeValue+`)`,
		txID, f.blockchainID, hash, position, f.policyID, f.policyVersion, position+1)
	mustExec(t, db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind, source,
			status, finality, allowlist_revision, event_time)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'transfer', 'indexer', ?, ?, ?, now())`,
		eventID, f.blockchainID, position, hash, txID, "totals:"+hash, hash, status, finality, f.revision)
	mustExec(t, db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
		VALUES (?, ?, ?, 'totals:0', 0, ?, ?, ?::numeric, ?, 'balance_delta')`,
		effectID, f.blockchainID, eventID, f.assetID, address, amount, amount)
	return eventID, effectID
}

func (f *ledgerFixture) confirm(t *testing.T, db *gorm.DB, eventID uuid.UUID) {
	t.Helper()
	mustExec(t, db, `UPDATE chain_events SET status = 'canonical', finality = 'confirmed' WHERE id = ?`, eventID)
}

func (f *ledgerFixture) postEffect(t *testing.T, db *gorm.DB, effectID uuid.UUID) {
	t.Helper()
	rawColumn, rawValue := f.rawAmount("abs(effect.amount)")
	mustExec(t, db, `
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount`+rawColumn+`, role,
			source_type, chain_effect_id, created_by, effective_at)
		SELECT gen_random_uuid(), ?, effect.blockchain_id, effect.chain_asset_id,
		       CASE WHEN effect.amount > 0 THEN 'credit' ELSE 'debit' END, abs(effect.amount)`+rawValue+`,
		       'chain_effect', 'chain_effect', effect.id, 'custody-totals-test', now()
		  FROM chain_effects AS effect WHERE effect.id = ?`, f.nativeAccount, effectID)
}

// The kept custody of an address and the kept count of the native treasury, trimmed; "-" for none.
func (f *ledgerFixture) custodyTotals(t *testing.T, address string) string {
	t.Helper()
	var totals string
	if err := f.db.Raw(`
		SELECT COALESCE((SELECT trim_scale(confirmed_amount)::text FROM chain_address_balances
		                  WHERE blockchain_id = ? AND chain_asset_id = ? AND address = ?), '-') || ' ' ||
		       COALESCE((SELECT trim_scale(posted)::text FROM treasury_posted_balances
		                  WHERE blockchain_id = ? AND chain_asset_id = ?), '-')`,
		f.blockchainID, f.assetID, address, f.blockchainID, f.assetID).Row().Scan(&totals); err != nil {
		t.Fatalf("read the kept totals: %v", err)
	}
	return totals
}

// The api's role writes and recounts no total; the runbook's checks find one the owner wrote by hand, and its repair
// restores it.
func TestTheCustodyTotalsAreWrittenOnlyByTheirTriggers(t *testing.T) {
	f := seedLedgerFixture(t, "TCustodyTotalsTreasury0000000001")
	mustExec(t, f.db, `ALTER TABLE ledger_postings DISABLE TRIGGER ledger_postings_reference_guard`)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		event, effect := f.movement(t, runtime, f.walletAddress, "4.5", "observed", "provisional", 10)
		f.confirm(t, runtime, event)
		f.postEffect(t, runtime, effect)
		f.post(t, runtime, posting{f.nativeAccount, "-1.25", uuid.Nil})
	})
	if got := f.custodyTotals(t, f.walletAddress); got != "4.5 3.25" {
		t.Fatalf("the treasury keeps %s, want 4.5 custody and 3.25 counted", got)
	}
	requireNoCustodyDrift(t, f.db, "after the writes")

	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for table, column := range map[string]string{"chain_address_balances": "confirmed_amount",
			"ledger_account_balances": "posted", "treasury_posted_balances": "posted", "wallet_movements": "amount"} {
			for _, write := range []string{`INSERT INTO ` + table + ` (` + column + `) VALUES (1)`,
				`UPDATE ` + table + ` SET ` + column + ` = 1`, `DELETE FROM ` + table} {
				testutil.RequireRefusal(t, runtime.Exec(write).Error, "42501", "permission denied for table "+table,
					"the runtime's "+write)
			}
		}
		for _, function := range []string{"recount_treasury_posted_balances(NULL)", "recount_wallet_movements(NULL)",
			"recount_wallet_movements_of_wallets(NULL)"} {
			name, _, _ := strings.Cut(function, "(")
			testutil.RequireRefusal(t, runtime.Exec(`SELECT public.`+function).Error, "42501",
				"permission denied for function "+name, "the runtime's "+function)
		}
	})
	if got := f.custodyTotals(t, f.walletAddress); got != "4.5 3.25" {
		t.Fatalf("after the refused writes the treasury keeps %s, want 4.5 3.25", got)
	}

	mustExec(t, f.db, `UPDATE chain_address_balances SET confirmed_amount = 1 WHERE address = ?`, f.walletAddress)
	mustExec(t, f.db, `UPDATE treasury_posted_balances SET posted = 9 WHERE blockchain_id = ?`, f.blockchainID)
	mustExec(t, f.db, `UPDATE wallet_movements SET amount = 7 WHERE wallet_id = ?`, f.walletID)
	if drifted := custodyTotalsDrift(t, f.db); len(drifted) != 3 {
		t.Fatalf("after three totals drifted the runbook's checks list %v, want the address, the treasury and the movement",
			drifted)
	}
	mustExec(t, f.db, runbookLedgerSQL(t, "BEGIN;\nLOCK TABLE public.chain_events, public.chain_effects, public.ledger_postings"))
	mustExec(t, f.db, runbookLedgerSQL(t, "BEGIN;\nLOCK TABLE public.chain_events, public.chain_effects, public.wallet_meta"))
	requireNoCustodyDrift(t, f.db, "the runbook's repairs")
	if got := f.custodyTotals(t, f.walletAddress); got != "4.5 3.25" {
		t.Fatalf("after the repair the treasury keeps %s, want 4.5 3.25", got)
	}
}

// The api's writes move every total it may not write: the triggers that keep them run as the schema owner. Most tests
// write as that owner, so only this one and treasurycustody's catch a trigger that runs as its writer.
func TestTheRuntimeMovesEveryKeptTotal(t *testing.T) {
	f := seedLedgerFixture(t, "TCustodyTotalsTreasury0000000002")
	const customer = "TCustodyTotalsCustomer0000000002"
	mustExec(t, f.db, `ALTER TABLE ledger_postings DISABLE TRIGGER ledger_postings_reference_guard`)
	// The api deletes neither: only a start-over does, as the owner.
	mustExec(t, f.db, `GRANT DELETE ON chain_effects, wallets TO fiatless_runtime`)
	wallet := uuid.New()
	kept := func() (totals string) {
		if err := f.db.Raw(`
			SELECT concat_ws(' ', COALESCE((SELECT trim_scale(confirmed_amount)::text FROM chain_address_balances
			                                 WHERE chain_asset_id = @asset AND address = @customer), '-'),
			                 COALESCE((SELECT trim_scale(posted)::text FROM ledger_account_balances
			                            WHERE ledger_account_id = @account), '-'),
			                 COALESCE((SELECT trim_scale(posted)::text FROM treasury_posted_balances
			                            WHERE chain_asset_id = @asset), '-'),
			                 COALESCE((SELECT trim_scale(sum(amount))::text FROM wallet_movements
			                            WHERE wallet_id = @wallet), '-'))`,
			map[string]any{"asset": f.assetID, "customer": customer, "account": f.nativeAccount, "wallet": wallet}).
			Row().Scan(&totals); err != nil {
			t.Fatal(err)
		}
		return totals
	}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		run := func(query string, args ...any) func() { return func() { mustExec(t, runtime, query, args...) } }
		var event, effect, unposted uuid.UUID
		for _, step := range []struct {
			name  string
			write func()
			// The address's custody, the account, the treasury's count and the wallet's movements.
			want string
		}{
			{"a confirmed effect", func() {
				event, effect = f.movement(t, runtime, customer, "4.5", "canonical", "confirmed", 10)
			}, "4.5 - - -"},
			{"a wallet made at its address", run(`
				INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
				SELECT ?, ?, meta_id, 1, 'm/44h/0h/0h/0/1' FROM wallets WHERE id = ?`, wallet, customer, f.walletID),
				"4.5 - - 4.5"},
			{"a deposit's posting", func() { f.postEffect(t, runtime, effect) }, "4.5 4.5 - 4.5"},
			{"a treasury's posting", func() { f.post(t, runtime, posting{f.nativeAccount, "-1.25", uuid.Nil}) },
				"4.5 3.25 -1.25 4.5"},
			{"a reorg", func() {
				mustExec(t, runtime, `UPDATE chain_events SET status = 'orphaned', finality = 'provisional' WHERE id = ?`, event)
			}, "0 3.25 -1.25 0"},
			{"the payment included again", func() { f.confirm(t, runtime, event) }, "4.5 3.25 -1.25 4.5"},
			{"an effect's amount corrected", func() {
				mustExec(t, runtime, `UPDATE chain_effects SET amount = 5 WHERE id = ?`, effect)
			}, "5 3.25 -1.25 5"},
			{"another effect", func() {
				_, unposted = f.movement(t, runtime, customer, "2", "canonical", "confirmed", 11)
			}, "7 3.25 -1.25 7"},
			{"that effect deleted", func() { mustExec(t, runtime, `DELETE FROM chain_effects WHERE id = ?`, unposted) },
				"5 3.25 -1.25 5"},
			{"the wallet moved away", run(`UPDATE wallets SET address = address || 'x' WHERE id = ?`, wallet),
				"5 3.25 -1.25 -"},
			{"the wallet moved back", run(`UPDATE wallets SET address = ? WHERE id = ?`, customer, wallet),
				"5 3.25 -1.25 5"},
			{"the wallet deleted", run(`DELETE FROM wallets WHERE id = ?`, wallet), "5 3.25 -1.25 -"},
			{"another network and its treasury", func() {
				seedBalanceNetwork(t, runtime, "tron", "0xcd8690dc", "TCustodyTotalsTreasury0000000003")
			}, "5 3.25 -1.25 -"},
		} {
			step.write()
			if got := kept(); got != step.want {
				t.Fatalf("%s: the kept totals are %s, want %s", step.name, got, step.want)
			}
		}
	})
}

// A session's first writes of effects, on a young network, must not fix how the totals' triggers read the session's
// later writes. After a one-row insert and a one-row update, 20,000 effects inserted in one statement read each event
// by key (a plan cached at the start read every event per effect: 7 s to 65 s an airdrop of 10,000 in the console
// scale test), and an update of all 20,000 finds its changed rows by grouping the old and new rows (a cached one-row
// plan joining the two compared every pair: 32 s).
func TestBigEffectWritesAfterAOneRowStartStayLinear(t *testing.T) {
	f := seedLedgerFixture(t, "TCustodyPlanTreasury000000000001")
	plain, err := f.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	// One session, so its plan cache is the one every statement below meets.
	plain.SetMaxOpenConns(1)
	mustExec(t, f.db, `ANALYZE`)
	f.movement(t, f.db, f.walletAddress, "1", "canonical", "confirmed", 2)
	first, effect := f.movement(t, f.db, f.walletAddress, "1", "canonical", "confirmed", 3)
	mustExec(t, f.db, `UPDATE chain_effects SET raw_amount = raw_amount WHERE id = ?`, effect)
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind, source,
			status, finality, allowlist_revision, event_time)
		SELECT gen_random_uuid(), blockchain_id, 4, block_hash, chain_transaction_id, event_key || ':' || n, tx_id,
		       event_kind, source, status, finality, allowlist_revision, event_time
		  FROM chain_events, generate_series(1, 20000) AS n WHERE id = ?`, first)
	var read int64
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		mustExec(t, tx, `SET LOCAL statement_timeout = '60s'`)
		insert := tx.Exec(`
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
			SELECT gen_random_uuid(), blockchain_id, id, 'plan:0', 0, ?, ?, 0.000001, '0.000001', 'balance_delta'
			  FROM chain_events WHERE event_key LIKE '%:%' AND block_position = 4`, f.assetID, f.walletAddress)
		if insert.Error != nil {
			return insert.Error
		}
		read = testutil.RowsRead(t, tx, "chain_events")
		return nil
	}); err != nil {
		t.Fatalf("20,000 effects after a one-row start: %v", err)
	}
	// The statement's own scan, then a few by key per effect; every event per effect is 400,000,000.
	if read > 400_000 {
		t.Fatalf("20,000 effects read %d events and index entries: the totals' trigger read every event per effect", read)
	}
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		// About a second when paired by hash; comparing every pair takes half a minute.
		mustExec(t, tx, `SET LOCAL statement_timeout = '10s'`)
		return tx.Exec(`UPDATE chain_effects SET raw_amount = raw_amount WHERE effect_key = 'plan:0'`).Error
	}); err != nil {
		t.Fatalf("an update of 20,000 effects after a one-row start: %v", err)
	}
	requireNoCustodyDrift(t, f.db, "after 20,000 effects")
}

// The recovery's probe of a payout's broadcast attempts (evmoutbound lockWithdrawal) reads them by the payout's index,
// whatever the statistics say: 20,000 attempts of other payouts, on statistics from before them, absent and fresh.
func TestAPayoutsBroadcastAttemptsAreFoundByIndex(t *testing.T) {
	f := seedLedgerFixture(t, "TCustodyAttemptsTreasury00000001")
	mustExec(t, f.db, `ANALYZE outbound_broadcast_attempts`)
	// Attempts without their intents: the probe reads neither the intent nor the payout.
	mustExec(t, f.db, `ALTER TABLE outbound_broadcast_attempts DROP CONSTRAINT fk_outbound_broadcast_attempts_intent`)
	testutil.WithTriggersDisabled(t, f.db, "outbound_broadcast_attempts", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO outbound_broadcast_attempts (
				id, signed_transaction_intent_id, withdrawal_id, blockchain_id, attempt_number, attempt_token,
				withdrawal_fencing_token, provider, worker_id, status, provider_reference, started_at, completed_at)
			SELECT gen_random_uuid(), gen_random_uuid(), md5('payout' || i % 5000)::uuid, ?, 1, gen_random_uuid(), 1,
			       'probe', 'probe', 'accepted', 'probe', now(), now()
			  FROM generate_series(1, 20000) AS i`, f.blockchainID)
	})
	const probe = `SELECT 1 FROM outbound_broadcast_attempts WHERE withdrawal_id = ?`
	for _, statistics := range []string{"before", "absent", "fresh"} {
		switch statistics {
		case "absent":
			mustExec(t, f.db, `SELECT pg_clear_relation_stats('public', 'outbound_broadcast_attempts')`)
		case "fresh":
			mustExec(t, f.db, `ANALYZE outbound_broadcast_attempts`)
		}
		var lines []string
		if err := f.db.Raw(`EXPLAIN (FORMAT TEXT) `+probe, uuid.New()).Scan(&lines).Error; err != nil {
			t.Fatal(err)
		}
		plan := strings.Join(lines, "\n")
		var read int64
		if err := f.db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(probe, uuid.New()).Error; err != nil {
				return err
			}
			read = testutil.RowsRead(t, tx, "outbound_broadcast_attempts")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan, "idx_outbound_broadcast_attempts_withdrawal") || read != 0 {
			t.Fatalf("statistics %s: the probe read %d of 20,000 attempts by plan %q, want the payout's index and none",
				statistics, read, plan)
		}
	}
}
