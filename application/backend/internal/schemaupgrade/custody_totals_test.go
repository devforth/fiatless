package schemaupgrade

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
	for _, check := range []string{"-- Addresses whose kept custody", "-- Treasuries whose kept count"} {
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
	// Rolled back below migration 198, a transaction still names its confirmation mode.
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

// Only the triggers write a total; the runbook's checks find one written past them, and its repair restores it.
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

	refusals := map[string]string{
		"chain_address_balances":   "a chain address balance is written only by the effects and events it sums",
		"treasury_posted_balances": "a treasury posted balance is written only by the postings it sums",
	}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for name, statement := range map[string]struct{ table, sql string }{
			"an address's insert": {"chain_address_balances", `
				INSERT INTO chain_address_balances (blockchain_id, chain_asset_id, address, confirmed_amount) VALUES (?, ?, 'x', 1)`},
			"an address's update": {"chain_address_balances", `
				UPDATE chain_address_balances SET confirmed_amount = confirmed_amount + 1 WHERE blockchain_id = ? AND chain_asset_id = ?`},

			"a treasury's insert": {"treasury_posted_balances", `
				INSERT INTO treasury_posted_balances (blockchain_id, chain_asset_id, posted) VALUES (?, gen_random_uuid(), 1)`},
			"a treasury's update": {"treasury_posted_balances", `
				UPDATE treasury_posted_balances SET posted = posted + 1 WHERE blockchain_id = ? AND chain_asset_id = ?`},
		} {
			args := []any{f.blockchainID, f.assetID}
			if strings.Contains(statement.sql, "gen_random_uuid") {
				args = args[:1]
			}
			testutil.RequireRefusal(t, runtime.Exec(statement.sql, args...).Error, "55000", refusals[statement.table],
				"the runtime's "+name)
		}
		// Nothing deletes a total: the runtime holds no such right.
		for _, table := range []string{"chain_address_balances", "treasury_posted_balances"} {
			testutil.RequireRefusal(t, runtime.Exec(`DELETE FROM `+table+` WHERE blockchain_id = ?`, f.blockchainID).Error,
				"42501", "permission denied for table "+table, "the runtime's delete from "+table)
		}
	})
	if got := f.custodyTotals(t, f.walletAddress); got != "4.5 3.25" {
		t.Fatalf("after the refused writes the treasury keeps %s, want 4.5 3.25", got)
	}

	testutil.WithTriggersDisabled(t, f.db, "chain_address_balances", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE chain_address_balances SET confirmed_amount = 1 WHERE address = ?`, f.walletAddress)
	})
	testutil.WithTriggersDisabled(t, f.db, "treasury_posted_balances", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE treasury_posted_balances SET posted = 9 WHERE blockchain_id = ?`, f.blockchainID)
	})
	if drifted := custodyTotalsDrift(t, f.db); len(drifted) != 2 {
		t.Fatalf("after two totals drifted the runbook's checks list %v, want the address and the treasury", drifted)
	}
	mustExec(t, f.db, runbookLedgerSQL(t, "BEGIN;\nLOCK TABLE public.chain_events, public.chain_effects"))
	requireNoCustodyDrift(t, f.db, "the runbook's repair")
	if got := f.custodyTotals(t, f.walletAddress); got != "4.5 3.25" {
		t.Fatalf("after the repair the treasury keeps %s, want 4.5 3.25", got)
	}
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
	for _, table := range []string{"chain_transactions", "chain_events", "chain_effects"} {
		mustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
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
		return tx.Raw(`SELECT COALESCE(sum(seq_tup_read), 0) FROM pg_stat_xact_user_tables WHERE relname = 'chain_events'`).
			Row().Scan(&read)
	}); err != nil {
		t.Fatalf("20,000 effects after a one-row start: %v", err)
	}
	// One scan of the events selects the statement's own rows; a trigger reading by scan would read millions.
	if read > 100_000 {
		t.Fatalf("20,000 effects read %d events by scan: the totals' trigger read every event per effect", read)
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
	mustExec(t, f.db, `ALTER TABLE outbound_broadcast_attempts SET (autovacuum_enabled = false)`)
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
			return tx.Raw(`SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0) FROM pg_stat_xact_user_tables
				WHERE relname = 'outbound_broadcast_attempts'`).Row().Scan(&read)
		}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan, "idx_outbound_broadcast_attempts_withdrawal") || read != 0 {
			t.Fatalf("statistics %s: the probe read %d of 20,000 attempts by plan %q, want the payout's index and none",
				statistics, read, plan)
		}
	}
}
