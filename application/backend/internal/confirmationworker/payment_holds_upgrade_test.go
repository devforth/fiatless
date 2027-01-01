package confirmationworker

import (
	"context"
	"io/fs"
	"testing"
	"testing/fstest"

	schemahead "github.com/devforth/fiatless/application/backend"
	"github.com/devforth/fiatless/application/backend/internal/migrate"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// The migrations as the release before the holds shipped them, less the two definitions that release spelled without
// payment_holds: nothing here asks them before the upgrade.
func migrationsBeforeHolds(t *testing.T) fs.FS {
	t.Helper()
	shipped := fstest.MapFS{}
	if err := fs.WalkDir(schemahead.Migrations, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := fs.ReadFile(schemahead.Migrations, path)
		shipped[path] = &fstest.MapFile{Data: data}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, added := range []string{"248_payment_holds.up.sql", "249_held_payment_returns.up.sql",
		"250_bitcoin_held_payment_returns.up.sql", "251_payment_holds_listing.up.sql",
		"252_failed_payout_twins.up.sql", "253_spent_coin_index.up.sql",
		"definitions/functions/protect_payment_hold.sql", "definitions/functions/held_payment.sql",
		"definitions/functions/held_payment_delivered.sql", "definitions/functions/withdrawal_transaction_outcome.sql",
		"definitions/functions/append_held_payment_event.sql", "definitions/functions/payout_limit_window.sql",
		"definitions/functions/notify_console_change.sql", "definitions/views/deposit_gap_outflows.sql"} {
		if shipped[added] == nil {
			t.Fatalf("premise: %s is not shipped", added)
		}
		delete(shipped, added)
	}
	return shipped
}

// A database of the baseline with a payment confirmed, posted and told is upgraded. Its late work announces nothing and
// holds nothing, with the setting off or on; a coin of the same payment that is told only now is held. A Bitcoin
// consolidation in flight keeps its network's one slot.
func TestAPaymentToldBeforeTheUpgradeIsNeitherToldAgainNorHeld(t *testing.T) {
	dsn := testutil.NewEmptyPostgresDatabase(t)
	up := func(migrations fs.FS) {
		t.Helper()
		if err := migrate.Main(context.Background(), migrations, t.Output(),
			[]string{"-database", testutil.PostgresVerifiedDSN(t, dsn), "up"}); err != nil {
			t.Fatalf("migrate up: %v", err)
		}
	}
	up(migrationsBeforeHolds(t))
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	fixture := seedConfirmedTransactionOn(t, db)
	linkTransactionToLedger(t, fixture)
	mustExec(t, db, `INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id, metadata)
		VALUES (gen_random_uuid(), ?, ?, '{}'::jsonb)`, fixture.blockchainID, fixture.assetID)
	mustExec(t, db, `INSERT INTO ledger_postings (id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
		role, source_type, chain_effect_id, created_by, effective_at, created_at)
		SELECT gen_random_uuid(), id, blockchain_id, chain_asset_id, 'credit', 12.5, 'chain_effect', 'chain_effect', ?,
		       'confirmation-worker', now(), now() FROM ledger_accounts WHERE chain_asset_id = ?`,
		fixture.ownedEffectID, fixture.assetID)
	mustExec(t, db, `
		INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id, payload, occurred_at)
		SELECT gen_random_uuid(), 'chain-transaction:' || payment.id || ':confirmed:canonicality-generation:' ||
		       payment.canonicality_generation, 'transaction.confirmed', 'chain_transaction', payment.id::text,
		       jsonb_build_object('transaction_id', payment.id, 'network_id', payment.blockchain_id, 'network', chain.code,
		           'tx_hash', payment.tx_hash, 'status', 'confirmed', 'block_hash', payment.inclusion_block_hash,
		           'confirmations', NULL, 'generation', payment.canonicality_generation, 'credits', jsonb_build_array(
		               jsonb_build_object('wallet_id', deposit.id, 'external_id', deposit.external_id, 'asset_id', asset.id,
		                   'asset', coin.code, 'amount', '12.5'))), now()
		  FROM chain_transactions AS payment
		  JOIN blockchains AS network ON network.id = payment.blockchain_id
		  JOIN chains AS chain ON chain.id = network.chain_id
		  JOIN deposit_wallets AS deposit ON deposit.address = ?
		  JOIN chain_assets AS asset ON asset.id = ?
		  JOIN coins AS coin ON coin.id = asset.coin_id
		 WHERE payment.id = ?`, fixture.depositAddress, fixture.assetID, fixture.transactionID)

	consolidation := func() error {
		return db.Exec(`INSERT INTO bitcoin_sweep_runs (id, blockchain_id, chain_asset_id, treasury_address, next_attempt_at,
			created_by) VALUES (gen_random_uuid(), ?, ?, 'treasury', now(), 'upgrade-test')`, fixture.blockchainID,
			fixture.assetID).Error
	}
	if err := consolidation(); err != nil {
		t.Fatal(err)
	}

	up(schemahead.Migrations)
	testutil.RequireRefusal(t, consolidation(), "23505", "uq_bitcoin_sweep_runs_in_flight",
		"a second consolidation beside the upgraded one")
	pass := func() (events, holds int) {
		t.Helper()
		mustExec(t, db, `INSERT INTO late_work_transactions (chain_transaction_id, blockchain_id) VALUES (?, ?)
			ON CONFLICT DO NOTHING`, fixture.transactionID, fixture.blockchainID)
		processor, err := NewProcessor(db, "upgrade-test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Drain(t.Context(), processor, fixture.blockchainID, lateLinkStream, 50); err != nil {
			t.Fatal(err)
		}
		return len(confirmedCredits(t, db, fixture.transactionID)), len(holdsOf(t, db, fixture.transactionID))
	}
	if events, holds := pass(); events != 1 || holds != 0 {
		t.Fatalf("with the setting off the upgraded payment has %d events and %d holds, want its one event", events, holds)
	}
	outbound.HoldPayments.Store(true)
	defer outbound.HoldPayments.Store(false)
	if events, holds := pass(); events != 1 || holds != 0 {
		t.Fatalf("with the setting on the upgraded payment has %d events and %d holds, want its one event", events, holds)
	}
	wallet := addCustomer(t, fixture, "TJRabPrwbZy45sbavfcjinPJC18kjpRTv8", "late-customer", 2)
	addLateEffect(t, fixture, &wallet, "TJRabPrwbZy45sbavfcjinPJC18kjpRTv8", "7")
	if events, holds := pass(); events != 2 || holds != 1 {
		t.Fatalf("a credit first told after the upgrade leaves %d events and %d holds, want 2 and its 1", events, holds)
	}
}
