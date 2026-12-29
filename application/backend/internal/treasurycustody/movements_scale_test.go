package treasurycustody

import (
	"fmt"
	"slices"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A transfer to each of 2,000 wallets of ours written in one statement, then orphaned by a reorg, and the runbook's
// movement check, all on no statistics: each effect finds its wallet of ours by its address. Joined to
// the wallets' meta, the lookup read every wallet of the network once per effect (5,000 transfers took 8.9 s).
func TestEachEffectFindsItsWalletByAddressOnNoStatistics(t *testing.T) {
	n := seedTotalsNetwork(t, "tron", "TMovementsScaleTreasury000000001", []string{"TMovementsScaleDeposit0000000001"},
		"TMovementsScaleStranger000000001", 1452)
	const wallets = 2000
	testutil.MustExec(t, n.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		SELECT gen_random_uuid(), 'TMovementsScaleCustomer' || lpad(i::text, 11, '0'), ?, 100 + i, 'm/0/' || (100 + i)
		  FROM generate_series(1, ?::int) AS i`, n.meta, wallets)
	transaction, event := uuid.New(), uuid.New()
	testutil.MustExec(t, n.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			effective_policy_id, effective_policy_version, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, required_position, confirmed_at,
			confirmation_calculated_at, scanner_stale)
		VALUES (?, ?, ?, ?, 30, ?, 'confirmed', true, ?, ?, 1, 1, 0, 100, 30, now(), now(), false)`,
		transaction, n.network, fmt.Sprintf("%064x", 0xa1d0), n.blocks[30], n.hash(30), n.policyID, n.policyVersion)
	testutil.MustExec(t, n.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind, source,
			status, finality, allowlist_revision, event_time)
		VALUES (?, ?, 30, ?, ?, 'airdrop', ?, 'transfer', 'indexer', 'canonical', 'confirmed', 1, now())`,
		event, n.network, n.hash(30), transaction, fmt.Sprintf("%064x", 0xa1d0))
	testutil.MustExec(t, n.db, `
		SELECT count(pg_clear_relation_stats('public', relname::text)) FROM pg_class
		 WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'i')`)
	testutil.MustExec(t, n.db, `DISCARD PLANS`)

	// What one statement read of the wallets, its triggers' reads included.
	readsWallets := func(step string, statement string, args ...any) {
		t.Helper()
		var read int64
		if err := n.db.Transaction(func(tx *gorm.DB) error {
			before := testutil.RowsRead(t, tx, "wallets")
			if err := tx.Exec(statement, args...).Error; err != nil {
				return err
			}
			read = testutil.RowsRead(t, tx, "wallets") - before
			return nil
		}); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		// A few by address per effect; every wallet per effect is 4,000,000.
		if read > 20*wallets {
			t.Fatalf("%s read %d wallet rows for %d transfers: each effect read every wallet of the network", step,
				read, wallets)
		}
		t.Logf("%s read %d wallet rows for %d transfers", step, read, wallets)
	}
	readsWallets("an airdrop written in one statement", `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
		SELECT gen_random_uuid(), ?, ?, 'airdrop:' || ours.derivation_index, ours.derivation_index, ?, ours.address, 1, '1',
		       'balance_delta'
		  FROM wallets AS ours WHERE ours.meta_id = ? AND ours.derivation_index > 100`, n.network, event, n.native, n.meta)
	readsWallets("the airdrop orphaned", `
		UPDATE chain_events SET status = 'orphaned', finality = 'provisional', updated_at = now() WHERE id = ?`, event)
	var drifted []map[string]any
	readsWallets("the runbook's movement check", runbookSQL(t, "-- Movements whose kept row"))
	if err := n.db.Raw(runbookSQL(t, "-- Movements whose kept row")).Scan(&drifted).Error; err != nil {
		t.Fatal(err)
	}
	var kept int64
	if err := n.db.Raw(`SELECT count(*) FROM wallet_movements WHERE chain_transaction_id = ? AND amount = 0`,
		transaction).Row().Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if len(drifted) != 0 || kept != wallets {
		t.Fatalf("after the reorg %d of %d movements keep 0 and the runbook's check lists %v", kept, wallets, drifted)
	}
}

// Addresses provisioned in one statement count their movements once for the statement: per wallet, each
// recount was planned again, 15 s for 10,000 wallets against 0.22 s.
func TestWalletsWrittenInOneStatementCountTheirMovementsOnce(t *testing.T) {
	n := seedTotalsNetwork(t, "tron", "TProvisionedTreasury00000000001", []string{"TProvisionedDeposit000000000001"},
		"TProvisionedStranger00000000001", 1453)
	if calls := testutil.FunctionCalls(t, n.db, "recount_wallet_movements_of_wallets", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
			SELECT gen_random_uuid(), 'TProvisioned' || lpad(i::text, 22, '0'), ?, 100 + i, 'm/0/' || (100 + i)
			  FROM generate_series(1, 20) AS i`, n.meta)
	}); calls != 1 {
		t.Fatalf("20 wallets written in one statement counted their movements in %d calls, want one", calls)
	}
}

// A session keeps the plans it made while the install was small, so each looks a new address up by its key already then:
// a scan of every wallet or movement, cheap on three, would be kept for thousands.
func TestAnAddressIssuedOnAnOldSessionReadsItsOwnRowsAlone(t *testing.T) {
	n := seedTotalsNetwork(t, "tron", "TOldSessionTreasury000000000001", []string{"TOldSessionDeposit0000000000001"},
		"TOldSessionStranger000000000001", 1454)
	if err := n.db.Transaction(func(tx *gorm.DB) error {
		testutil.MustExec(t, tx, `ANALYZE`)
		// The scans of either table but by an index led by its first column, the wallet.
		scans := func() (read []string) {
			if err := tx.Raw(`
				SELECT read.relname || ' ' || pg_stat_get_xact_numscans(read.oid)
				  FROM pg_class AS read LEFT JOIN pg_index AS key ON key.indexrelid = read.oid
				 WHERE COALESCE(key.indrelid, read.oid) IN ('public.wallets'::regclass, 'public.wallet_movements'::regclass)
				   AND key.indkey[0] IS DISTINCT FROM 1 ORDER BY 1`).Scan(&read).Error; err != nil {
				t.Fatal(err)
			}
			return read
		}
		before := scans()
		// A statement's plan is kept from its sixth run on.
		for index := range 7 {
			testutil.MustExec(t, tx, `
				INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
				VALUES (gen_random_uuid(), 'TOldSession' || ?::int, ?, 100 + ?::int, 'm/0/' || (100 + ?::int))`,
				index, n.meta, index, index)
		}
		if after := scans(); !slices.Equal(after, before) {
			t.Errorf("addresses issued on a small install scanned %q, before them %q: want each read by its wallet alone",
				after, before)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
