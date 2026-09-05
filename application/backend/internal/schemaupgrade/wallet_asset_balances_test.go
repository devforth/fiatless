package schemaupgrade

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"
)

// balanceFixture is one provisioned network plus the rows migration 11's view
// reads. Effects are written with a NULL wallet_id ON PURPOSE: that is the shape
// the treasury's own effects have, and it is why the view matches on address. A
// view rewritten to join chain_effects.wallet_id would report every wallet here
// as empty, and these tests would go red instead of the console going blank.
type balanceFixture struct {
	db            *gorm.DB
	blockchainID  uuid.UUID
	assetID       uuid.UUID
	walletID      uuid.UUID
	walletAddress string
	policyID      uuid.UUID
	policyVersion int64
	revision      int64
	seq           int
}

// requiredConfirmations is 2 rather than 1 so a 'confirming' transaction is
// representable at all: ck_chain_transactions_confirmation_state demands
// 0 < current < required for that state, which one confirmation cannot satisfy.
const requiredConfirmations = 2

func seedBalanceFixture(t *testing.T, namespace, reference, walletAddress string) *balanceFixture {
	t.Helper()

	db := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	mustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Balance View Coin', 'BVC', true)`, coinID, "bvc-"+suffix)
	mustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Balance View Chain', 'BVC', ?, true)`,
		chainID, "bvc-"+suffix, coinID)
	mustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Balance view test', 'BVC', 'testnet')`, blockchainID, chainID)

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: namespace, Reference: reference,
		NativeDecimals: 6, RequiredConfirmations: requiredConfirmations,
		ProvisioningReason: "wallet balance view test", VerificationSource: "test",
	}}, "wallet-balance-view-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}

	f := &balanceFixture{db: db, blockchainID: blockchainID, walletAddress: walletAddress}
	if err := db.Raw(`
		SELECT id, registered_revision FROM chain_assets
		 WHERE blockchain_id = ? AND standard = 'native'`, blockchainID,
	).Row().Scan(&f.assetID, &f.revision); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}
	if err := db.Raw(`
		SELECT head.policy_id, head.policy_version
		  FROM confirmation_policy_heads AS head WHERE head.blockchain_id = ?`, blockchainID,
	).Row().Scan(&f.policyID, &f.policyVersion); err != nil {
		t.Fatalf("load the confirmation policy head: %v", err)
	}

	metaID := uuid.New()
	f.walletID = uuid.New()
	mustExec(t, db, `
		INSERT INTO wallet_meta (id, main_wallet, last_index, blockchain_id)
		VALUES (?, ?, 0, ?)`, metaID, walletAddress, blockchainID)
	mustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, index, derivation_path)
		VALUES (?, ?, ?, 0, 'm/44h/0h/0h/0/0')`, f.walletID, walletAddress, metaID)
	return f
}

// effect writes one chain_transaction, one chain_event and one chain_effect,
// then returns. The confirmation snapshot columns are derived from txState
// because ck_chain_transactions_calculation_shape,
// ck_chain_transactions_confirmation_state and
// ck_chain_transactions_state_timestamps each pin a different part of it.
func (f *balanceFixture) effect(
	t *testing.T, txState, eventStatus, finality, kind, address, amount string,
) {
	t.Helper()

	var current, remaining, progress int64
	inclusion, required := "NULL", "NULL"
	confirmedAt, revertedAt := "NULL", "NULL"
	switch txState {
	case "confirmed":
		current, remaining, progress = requiredConfirmations, 0, 100
		inclusion, required = "100", "101"
		confirmedAt = "now()"
	case "confirming":
		current, remaining, progress = 1, requiredConfirmations-1, 50
		inclusion, required = "100", "101"
	case "detected":
		current, remaining, progress = 0, requiredConfirmations, 0
	case "reverted":
		current, remaining, progress = 0, requiredConfirmations, 0
		revertedAt = "now()"
	default:
		t.Fatalf("unsupported chain transaction state %q", txState)
	}

	f.seq++
	key := fmt.Sprintf("bvc:%d", f.seq)
	txID, eventID := uuid.New(), uuid.New()
	mustExec(t, f.db, fmt.Sprintf(`
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_position, state,
			effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, required_position,
			confirmed_at, reverted_at, confirmation_calculated_at, scanner_stale
		) VALUES (?, ?, ?, %s, ?, ?, ?, 'count', %d, ?, ?, ?, %s, %s, %s, now(), false)`,
		inclusion, requiredConfirmations, required, confirmedAt, revertedAt),
		txID, f.blockchainID, "0x"+strings.Repeat("a", 55)+key[4:], txState,
		f.policyID, f.policyVersion, current, remaining, progress)

	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, chain_transaction_id, event_key, tx_id, event_kind,
			source, status, finality, allowlist_revision
		) VALUES (?, ?, ?, ?, ?, 'transfer', 'indexer', ?, ?, ?)`,
		eventID, f.blockchainID, txID, key, key, eventStatus, finality, f.revision)

	mustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 0, ?, NULL, ?, ?::numeric, ?, ?)`,
		uuid.New(), f.blockchainID, eventID, key, f.assetID,
		address, amount, amount, kind)
}

type balanceRow struct {
	Confirmed   string
	Pending     string
	EffectCount int64
}

// read returns the view's row for the fixture's wallet. rows is how many the
// view produced: exactly one is part of the assertion, since a fan-out in any
// join would double every amount.
func (f *balanceFixture) read(t *testing.T) (row balanceRow, rows int) {
	t.Helper()

	found, err := f.db.Raw(`
		SELECT trim_scale(confirmed_amount)::text, trim_scale(pending_amount)::text,
		       effect_count
		  FROM wallet_asset_balances WHERE wallet_id = ?`, f.walletID).Rows()
	if err != nil {
		t.Fatalf("read wallet_asset_balances: %v", err)
	}
	defer func() { _ = found.Close() }()
	for found.Next() {
		rows++
		if err := found.Scan(&row.Confirmed, &row.Pending, &row.EffectCount); err != nil {
			t.Fatalf("scan wallet_asset_balances: %v", err)
		}
	}
	if err := found.Err(); err != nil {
		t.Fatalf("iterate wallet_asset_balances: %v", err)
	}
	return row, rows
}

func mustExec(t *testing.T, db *gorm.DB, query string, args ...any) {
	t.Helper()

	if err := db.Exec(query, args...).Error; err != nil {
		t.Fatalf("exec %s: %v", strings.Fields(query)[2], err)
	}
}

// TestTheBalanceViewCountsOnlyConfirmedCanonicalEffects is migration 11's money
// assertion: the view's confirmed_amount is the projection
// loadConfirmedNativeAtomic builds a sweep plan from, and its pending_amount is
// everything canonical that has not landed yet.
//
// Every excluded row carries an amount far larger than the included ones — 9000,
// 40000, 200000, 800000 against a total of 106 — so a filter that leaks cannot
// produce the expected number by accident. A fixture whose right and wrong
// answers are equal is how a passing test hides a broken view.
func TestTheBalanceViewCountsOnlyConfirmedCanonicalEffects(t *testing.T) {
	t.Cleanup(startPostgres(t))
	address := "TBalanceViewDepositWalletAddress11"
	f := seedBalanceFixture(t, "tron", "2b6653dc", address)

	// Counted: canonical, confirmed-or-finalized, transaction confirmed, and a
	// kind the ledger treats as a balance movement.
	f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, "100")
	f.effect(t, "confirmed", "canonical", "finalized", "balance_delta", address, "7")
	f.effect(t, "confirmed", "canonical", "confirmed", "fee", address, "-1")

	// Pending: canonical, but the transaction has not landed.
	f.effect(t, "confirming", "canonical", "provisional", "balance_delta", address, "3000")
	f.effect(t, "detected", "canonical", "provisional", "balance_delta", address, "500")

	// Neither: one exclusion per filter the view carries.
	f.effect(t, "reverted", "canonical", "confirmed", "balance_delta", address, "9000")
	f.effect(t, "confirmed", "orphaned", "confirmed", "balance_delta", address, "40000")
	f.effect(t, "confirmed", "canonical", "provisional", "balance_delta", address, "200000")
	f.effect(t, "confirmed", "canonical", "confirmed", "utxo_created", address, "800000")

	row, rows := f.read(t)
	if rows != 1 {
		t.Fatalf("wallet_asset_balances rows = %d, want 1; more than one means a join fans out", rows)
	}
	if row.Confirmed != "106" {
		t.Errorf("confirmed_amount = %s, want 106 (100 + 7 - 1 fee)", row.Confirmed)
	}
	if row.Pending != "3500" {
		t.Errorf("pending_amount = %s, want 3500 (3000 confirming + 500 detected)", row.Pending)
	}
	// Eight of the nine effects survive the kind filter; the reverted one is the
	// only state effect_count excludes.
	if row.EffectCount != 7 {
		t.Errorf("effect_count = %d, want 7", row.EffectCount)
	}
}

// TestTheBalanceViewFoldsAddressCaseOnlyOnEIP155 pins the one predicate that can
// silently answer zero.
//
// EVM stores a checksummed address and emits lowercase effects, so the view has
// to fold. Tron stores base58check, where case is identity: folding there matches
// nothing, and the wallet reports empty rather than reporting an error. Both
// halves are asserted against a positive control on the same wallet, so neither
// can pass by returning nothing.
func TestTheBalanceViewFoldsAddressCaseOnlyOnEIP155(t *testing.T) {
	t.Cleanup(startPostgres(t))

	t.Run("eip155 folds", func(t *testing.T) {
		checksummed := "0xAbC0000000000000000000000000000000000123"
		f := seedBalanceFixture(t, "eip155", "11155111", checksummed)
		f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta",
			strings.ToLower(checksummed), "42")

		row, rows := f.read(t)
		if rows != 1 {
			t.Fatalf("rows = %d, want 1: an EIP-55 wallet did not match its lowercase effects", rows)
		}
		if row.Confirmed != "42" {
			t.Errorf("confirmed_amount = %s, want 42", row.Confirmed)
		}
	})

	t.Run("base58 does not fold", func(t *testing.T) {
		address := "TBalanceViewTronWalletAddress99999"
		f := seedBalanceFixture(t, "tron", "2b6653dc", address)
		// The positive control. Without it a view that matched nothing at all
		// would pass this test.
		f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, "42")
		// A different account that happens to be this one lowercased. On Tron
		// these are two addresses, not two spellings of one.
		f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta",
			strings.ToLower(address), "500000")

		row, rows := f.read(t)
		if rows != 1 {
			t.Fatalf("rows = %d, want 1", rows)
		}
		if row.Confirmed != "42" {
			t.Errorf("confirmed_amount = %s, want 42; a folded base58 predicate "+
				"credited this wallet with another account's 500000", row.Confirmed)
		}
	})
}

// TestVersionElevensRollbackRefusesToDestroyMoneyEvidence proves migration 11's
// own copy of the emptiness guard, not the class.
//
// TestTheBaselineTeardownRefusesToDestroyMoneyEvidence runs every down at or
// above version 8 in ONE transaction, so version 10's identical guard fires
// whether or not 11 carries one — 11's copy could be missing entirely and that
// test would still be green. A real rollback is not one transaction: `migrate
// down 1` runs THIS file alone, commits, and stops. So this runs THIS file
// alone.
//
// The other half — that an EMPTY database still tears down, so the guard is not
// simply refusing everything — is scripts/migrations/prove-reversible.sh, whose
// phase 2 takes a fresh install all the way down through this file.
func TestVersionElevensRollbackRefusesToDestroyMoneyEvidence(t *testing.T) {
	t.Cleanup(startPostgres(t))
	address := "TBalanceViewRollbackWalletAddress1"
	f := seedBalanceFixture(t, "tron", "2b6653dc", address)
	f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, "5")

	err := f.db.Transaction(func(tx *gorm.DB) error {
		return tx.Exec(testutil.ConcatenatedDownMigrationsFrom(t, 11)).Error
	})
	requireSQLState(t, err, "55000", "version 11 rollback over a populated database")
	if err != nil && !strings.Contains(err.Error(), "refusing to roll back the v1 baseline") {
		t.Errorf("rollback error = %v, want the v1 baseline evidence refusal", err)
	}

	// A refusal that still dropped the view would be worse than no guard: the
	// operator reads "refused" and believes nothing happened.
	var viewExists bool
	if err := f.db.Raw(
		`SELECT to_regclass('public.wallet_asset_balances') IS NOT NULL`,
	).Scan(&viewExists).Error; err != nil {
		t.Fatal(err)
	}
	if !viewExists {
		t.Error("the refused rollback dropped public.wallet_asset_balances anyway")
	}
}

// TestTheConsoleReadsTheViewAndNotTheMoneyTables is the privilege half of
// migration 11.
//
// The view exists so fiatless_admin never needs SELECT on chain_effects. Both
// facts have to hold at once: granting the view while the raw tables stayed open
// would be pointless, and closing the raw tables while the view was unreadable
// would leave the console with no balance at all. A view runs with its owner's
// privileges, which is what makes the pair possible.
func TestTheConsoleReadsTheViewAndNotTheMoneyTables(t *testing.T) {
	t.Cleanup(startPostgres(t))
	address := "TBalanceViewConsoleWalletAddress12"
	f := seedBalanceFixture(t, "tron", "2b6653dc", address)
	f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, "77")

	testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(adminDB *gorm.DB) {
		var confirmed string
		if err := adminDB.Raw(`
			SELECT trim_scale(confirmed_amount)::text
			  FROM wallet_asset_balances WHERE wallet_id = ?`, f.walletID,
		).Row().Scan(&confirmed); err != nil {
			t.Fatalf("fiatless_admin SELECT on wallet_asset_balances: %v", err)
		}
		if confirmed != "77" {
			t.Errorf("confirmed_amount as fiatless_admin = %s, want 77", confirmed)
		}

		// The SQLSTATE is named. "The select was refused" is satisfied by a
		// misspelled relation (42P01), which would make this pass against a
		// role that could read every money table.
		for _, relation := range []string{
			"chain_effects", "chain_events", "chain_assets", "chain_runtime_identities",
		} {
			var count int64
			err := adminDB.Raw(`SELECT count(*) FROM ` + relation).Scan(&count).Error
			requireSQLState(t, err, "42501", "fiatless_admin SELECT on "+relation)
		}
	})
}
