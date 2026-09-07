package schemaupgrade

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"
)

// balanceFixture is one provisioned network plus the rows migrations 11 and 12's
// views read. Effects are written with a NULL wallet_id ON PURPOSE: that is the
// shape the treasury's own effects have, and it is why the views match on
// address. A view rewritten to join chain_effects.wallet_id would report every
// wallet here as empty, and these tests would go red instead of the console
// going blank.
type balanceFixture struct {
	db            *gorm.DB
	blockchainID  uuid.UUID
	assetID       uuid.UUID
	walletID      uuid.UUID
	walletAddress string
	// The seeded coin's code and symbol, deliberately different strings: the
	// view has to report the code, and a code that happened to equal the symbol
	// would let a view reading the wrong column pass.
	coinCode      string
	coinSymbol    string
	policyID      uuid.UUID
	policyVersion int64
	revision      int64
	seq           int
}

// requiredConfirmations is 2 rather than 1 so a 'confirming' transaction is
// representable at all: ck_chain_transactions_confirmation_state demands
// 0 < current < required for that state, which one confirmation cannot satisfy.
const requiredConfirmations = 2

// balanceViewBlockTime is the block time every seeded event carries, offset by
// the fixture's sequence so no two events share one. It is deliberately months
// in the past while confirmed_at is now(): that is the owner's live data, where
// 178 transactions from 2026-03-26 were all stamped confirmed inside one
// two-minute window on 2026-09-02 as the confirmation worker caught up. A view
// reading confirmed_at answers with today; one reading event_time answers with
// the block. Nothing else in this fixture can tell those two apart.
const balanceViewBlockTime = "2026-03-26 06:27:15+00"

func seedBalanceFixture(t *testing.T, namespace, reference, walletAddress string) *balanceFixture {
	t.Helper()

	db := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	coinCode := "bvc-" + suffix
	mustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Balance View Coin', 'BVC', true)`, coinID, coinCode)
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

	f := &balanceFixture{
		db: db, blockchainID: blockchainID, walletAddress: walletAddress,
		coinCode: coinCode, coinSymbol: "BVC",
	}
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

// seededEffect is what effect() hands back: the transaction and event it wrote,
// so a caller can hang a second effect on the same transaction, plus the block
// time as POSTGRES rendered it. The time is read back rather than formatted in
// Go because the assertion compares it to another value the same session
// rendered, and a Go-side format string would be asserting the test's own
// timezone handling instead of the view's.
type seededEffect struct {
	transactionID uuid.UUID
	eventID       uuid.UUID
	blockTime     string
}

// effect writes one chain_transaction, one chain_event and one chain_effect. The
// confirmation snapshot columns are derived from txState because
// ck_chain_transactions_calculation_shape,
// ck_chain_transactions_confirmation_state and
// ck_chain_transactions_state_timestamps each pin a different part of it.
func (f *balanceFixture) effect(
	t *testing.T, txState, eventStatus, finality, kind, address, amount string,
) seededEffect {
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
	seeded := seededEffect{transactionID: uuid.New(), eventID: uuid.New()}
	mustExec(t, f.db, fmt.Sprintf(`
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_position, state,
			effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, required_position,
			confirmed_at, reverted_at, confirmation_calculated_at, scanner_stale
		) VALUES (?, ?, ?, %s, ?, ?, ?, 'count', %d, ?, ?, ?, %s, %s, %s, now(), false)`,
		inclusion, requiredConfirmations, required, confirmedAt, revertedAt),
		seeded.transactionID, f.blockchainID,
		fmt.Sprintf("0x%s%02d", strings.Repeat("a", 62), f.seq), txState,
		f.policyID, f.policyVersion, current, remaining, progress)

	// Each event's block time is the shared base plus its sequence, so the rows
	// are strictly ordered and the LAST one seeded is the latest. Tests that care
	// which row wins a max() therefore control it by seeding order.
	if err := f.db.Raw(`
		INSERT INTO chain_events (
			id, blockchain_id, chain_transaction_id, event_key, tx_id, event_kind,
			source, status, finality, allowlist_revision, event_time
		) VALUES (?, ?, ?, ?, ?, 'transfer', 'indexer', ?, ?, ?,
		          timestamptz '`+balanceViewBlockTime+`' + make_interval(secs => ?))
		RETURNING event_time::text`,
		seeded.eventID, f.blockchainID, seeded.transactionID, key, key,
		eventStatus, finality, f.revision, f.seq,
	).Row().Scan(&seeded.blockTime); err != nil {
		t.Fatalf("insert chain_events: %v", err)
	}

	f.effectOn(t, seeded, 0, kind, address, amount)
	return seeded
}

// effectOn writes one more chain_effect onto an already-seeded event. A transfer
// and the fee it paid are two effects of ONE transaction, which is the shape
// that tells count(DISTINCT chain_transactions.id) apart from a count of effect
// rows; nothing else in this fixture does.
func (f *balanceFixture) effectOn(
	t *testing.T, on seededEffect, index int, kind, address, amount string,
) {
	t.Helper()

	mustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, ?, ?, NULL, ?, ?::numeric, ?, ?)`,
		uuid.New(), f.blockchainID, on.eventID,
		fmt.Sprintf("%s:%d", on.eventID, index), index, f.assetID,
		address, amount, amount, kind)
}

type balanceRow struct {
	CoinCode         string
	Symbol           string
	Confirmed        string
	Pending          string
	TransactionCount int64
	LastActivity     string
	// Migration 17's coverage columns. HistoryStatus is COALESCEd to the empty
	// string: NULL is the view's answer for a wallet nothing tracks.
	HistoryStatus   string
	HistoryComplete bool
}

// read returns the view's row for the fixture's wallet. rows is how many the
// view produced: exactly one is part of the assertion, since a fan-out in any
// join would double every amount.
//
// last_activity_at is COALESCEd to the empty string rather than scanned into a
// nullable, so "the view returned NULL" is an assertable value here instead of
// a scan error.
func (f *balanceFixture) read(t *testing.T) (row balanceRow, rows int) {
	t.Helper()
	return f.readWallet(t, f.walletID)
}

func (f *balanceFixture) readWallet(t *testing.T, walletID uuid.UUID) (row balanceRow, rows int) {
	t.Helper()

	found, err := f.db.Raw(`
		SELECT COALESCE(coin_code, ''), symbol,
		       trim_scale(confirmed_amount)::text, trim_scale(pending_amount)::text,
		       transaction_count, COALESCE(last_activity_at::text, ''),
		       COALESCE(history_sync_status, ''), history_complete
		  FROM wallet_asset_balances WHERE wallet_id = ?`, walletID).Rows()
	if err != nil {
		t.Fatalf("read wallet_asset_balances: %v", err)
	}
	defer func() { _ = found.Close() }()
	for found.Next() {
		rows++
		if err := found.Scan(
			&row.CoinCode, &row.Symbol, &row.Confirmed, &row.Pending,
			&row.TransactionCount, &row.LastActivity,
			&row.HistoryStatus, &row.HistoryComplete,
		); err != nil {
			t.Fatalf("scan wallet_asset_balances: %v", err)
		}
	}
	if err := found.Err(); err != nil {
		t.Fatalf("iterate wallet_asset_balances: %v", err)
	}
	return row, rows
}

type walletTransactionRow struct {
	ID                 string
	ChainTransactionID string
	State              string
	Amount             string
	BlockTime          string

	// The confirmation snapshot the shared ConfirmationProgress component reads.
	// Selecting all eight is itself the assertion that the view carries them: a
	// column the view stopped exposing fails this query with 42703 rather than
	// degrading into "Phase unavailable" on a Bitcoin or XRPL wallet page.
	Mode         string
	Current      int64
	Required     int64
	Remaining    int64
	Progress     int64
	ScannerStale bool
	CurrentPhase string
	TargetPhase  string
}

// transactions returns migration 12's wallet_transactions rows for the fixture's
// wallet and asset, in block order — the filter and ordering the console's click
// through from transaction_count uses.
func (f *balanceFixture) transactions(t *testing.T) []walletTransactionRow {
	t.Helper()

	found, err := f.db.Raw(`
		SELECT id, chain_transaction_id::text, state,
		       trim_scale(wallet_amount)::text, COALESCE(event_time::text, ''),
		       confirmation_mode, current_confirmation_count, required_confirmation_count,
		       remaining_confirmation_count, progress_percent, scanner_stale,
		       COALESCE(current_phase, ''), COALESCE(target_phase, '')
		  FROM wallet_transactions
		 WHERE wallet_id = ? AND chain_asset_id = ?
		 ORDER BY event_time`, f.walletID, f.assetID).Rows()
	if err != nil {
		t.Fatalf("read wallet_transactions: %v", err)
	}
	defer func() { _ = found.Close() }()

	var rows []walletTransactionRow
	for found.Next() {
		var row walletTransactionRow
		if err := found.Scan(&row.ID, &row.ChainTransactionID, &row.State,
			&row.Amount, &row.BlockTime, &row.Mode, &row.Current, &row.Required,
			&row.Remaining, &row.Progress, &row.ScannerStale,
			&row.CurrentPhase, &row.TargetPhase); err != nil {
			t.Fatalf("scan wallet_transactions: %v", err)
		}
		rows = append(rows, row)
	}
	if err := found.Err(); err != nil {
		t.Fatalf("iterate wallet_transactions: %v", err)
	}
	return rows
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
	// kind the ledger treats as a balance movement. The fee is an effect of the
	// SAME transaction as the transfer, which is what a chain actually produces
	// and what keeps transaction_count below the number of effect rows.
	transfer := f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, "100")
	f.effectOn(t, transfer, 1, "fee", address, "-1")
	f.effect(t, "confirmed", "canonical", "finalized", "balance_delta", address, "7")

	// Pending: canonical, but the transaction has not landed.
	f.effect(t, "confirming", "canonical", "provisional", "balance_delta", address, "3000")
	f.effect(t, "detected", "canonical", "provisional", "balance_delta", address, "500")

	// Neither: one exclusion per filter the view carries.
	f.effect(t, "confirmed", "orphaned", "confirmed", "balance_delta", address, "40000")
	f.effect(t, "confirmed", "canonical", "provisional", "balance_delta", address, "200000")
	f.effect(t, "confirmed", "canonical", "confirmed", "utxo_created", address, "800000")
	// Seeded last so it holds the LATEST block time: last_activity_at must skip
	// it, and a max() without the reverted filter would answer with this row.
	reverted := f.effect(t, "reverted", "canonical", "confirmed", "balance_delta", address, "9000")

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
	// Eight effects survive the kind filter and seven of those are not reverted,
	// but they belong to six transactions, because the fee shares a transaction
	// with the 100. Counting rows rather than transactions answers 7 here.
	if row.TransactionCount != 6 {
		t.Errorf("transaction_count = %d, want 6; 7 would be a count of effect rows", row.TransactionCount)
	}
	if row.LastActivity == reverted.blockTime {
		t.Errorf("last_activity_at = %s, which is the REVERTED transaction's block: "+
			"a wallet's last activity cannot be a block that undid itself", row.LastActivity)
	}
}

// TestTheBalanceViewReportsBlockTimeAndNotConfirmationTime is the defect the
// owner found by reading the screen.
//
// last_confirmed_at was max(chain_transactions.confirmed_at) — when the
// confirmation worker stamped the row. The owner's wallets showed activity on
// 2026-09-02 for blocks mined on 2026-03-26, because the worker caught up on 178
// transactions inside two minutes. Both halves are asserted: the answer IS the
// block time, and it is NOT the confirmation time, against a fixture where those
// are 160 days apart.
func TestTheBalanceViewReportsBlockTimeAndNotConfirmationTime(t *testing.T) {
	t.Cleanup(startPostgres(t))
	address := "TBalanceViewBlockTimeWalletAddr123"
	f := seedBalanceFixture(t, "tron", "2b6653dc", address)

	f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, "11")
	latest := f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, "13")
	// A later block, but reverted, so it must not become the wallet's activity.
	f.effect(t, "reverted", "canonical", "confirmed", "balance_delta", address, "700000")

	row, rows := f.read(t)
	if rows != 1 {
		t.Fatalf("wallet_asset_balances rows = %d, want 1", rows)
	}
	if row.LastActivity != latest.blockTime {
		t.Errorf("last_activity_at = %q, want the latest non-reverted block time %q",
			row.LastActivity, latest.blockTime)
	}

	var confirmedAt string
	if err := f.db.Raw(
		`SELECT max(confirmed_at)::text FROM chain_transactions WHERE blockchain_id = ?`,
		f.blockchainID,
	).Row().Scan(&confirmedAt); err != nil {
		t.Fatal(err)
	}
	if row.LastActivity == confirmedAt {
		t.Errorf("last_activity_at = %q, which is max(confirmed_at): the view is still "+
			"reporting when the confirmation worker ran, not when the block was mined",
			row.LastActivity)
	}
	if row.TransactionCount != 2 {
		t.Errorf("transaction_count = %d, want 2; the reverted transaction is not one", row.TransactionCount)
	}
}

// TestWalletTransactionsListsOneSignedRowPerTransaction is migration 12's second
// view: what the console opens when an operator clicks transaction_count.
//
// One row per wallet, asset and transaction, carrying the signed amount that
// wallet gained or lost. A transfer and its fee collapse into that one number,
// which is the whole reason the list is not a projection of chain_effects. The
// foreign-address row carries 500000 against amounts around a thousand, so an
// address predicate that leaked could not produce these rows by accident.
func TestWalletTransactionsListsOneSignedRowPerTransaction(t *testing.T) {
	t.Cleanup(startPostgres(t))
	address := "TWalletTransactionsWalletAddr45678"
	f := seedBalanceFixture(t, "tron", "2b6653dc", address)

	credit := f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, "1032.731")
	f.effectOn(t, credit, 1, "fee", address, "-0.9")
	debit := f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, "-1031.1015")
	// Still confirming. The list carries no state filter on purpose — an
	// operator needs to see what has not landed — and this row is also the one
	// whose confirmation snapshot is mid-flight rather than all zeroes.
	pending := f.effect(t, "confirming", "canonical", "provisional", "balance_delta", address, "5")
	// Another account entirely. Its effects are on this blockchain and this
	// asset, so only the address predicate keeps them out of this wallet's list.
	f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta",
		"TSomeOtherAccountEntirelyAddr9999", "500000")

	rows := f.transactions(t)
	if len(rows) != 3 {
		t.Fatalf("wallet_transactions rows = %d, want 3 (one per transaction, not per effect): %+v",
			len(rows), rows)
	}
	if rows[0].ChainTransactionID != credit.transactionID.String() ||
		rows[1].ChainTransactionID != debit.transactionID.String() ||
		rows[2].ChainTransactionID != pending.transactionID.String() {
		t.Fatalf("rows are not the three seeded transactions in block order: %+v", rows)
	}

	// The confirmation snapshot the console's shared ConfirmationProgress
	// component renders. The confirming row is the one that can tell a real
	// column from a constant: every counter on a confirmed row is 0 or 100.
	if rows[2].State != "confirming" {
		t.Errorf("state = %q, want confirming; the list must not hide what has not landed",
			rows[2].State)
	}
	if rows[2].Mode != "count" || rows[2].Current != 1 ||
		rows[2].Required != requiredConfirmations || rows[2].Remaining != 1 ||
		rows[2].Progress != 50 || rows[2].ScannerStale {
		t.Errorf("confirmation snapshot = %+v, want mode count, 1 of %d, 1 remaining, 50%%, not stale",
			rows[2], requiredConfirmations)
	}
	if rows[2].CurrentPhase != "" || rows[2].TargetPhase != "" {
		t.Errorf("phases = (%q, %q), want empty for a count-mode transaction",
			rows[2].CurrentPhase, rows[2].TargetPhase)
	}
	// 1032.731 - 0.9: the transfer and the fee it paid, as one number.
	if rows[0].Amount != "1031.831" {
		t.Errorf("wallet_amount = %s, want 1031.831 (1032.731 credit less the 0.9 fee)", rows[0].Amount)
	}
	if rows[1].Amount != "-1031.1015" {
		t.Errorf("wallet_amount = %s, want -1031.1015; a view that dropped the sign "+
			"would show every withdrawal as a deposit", rows[1].Amount)
	}
	if rows[0].BlockTime != credit.blockTime {
		t.Errorf("event_time = %q, want the block time %q", rows[0].BlockTime, credit.blockTime)
	}

	// AdminForth keys a row by id, so two rows sharing one would render as one.
	// The composition is asserted rather than just its uniqueness: an id that
	// happened to be unique but was not wallet:asset:transaction would break the
	// console's filter without breaking a uniqueness check.
	seen := map[string]bool{}
	for _, row := range rows {
		want := fmt.Sprintf("%s:%s:%s", f.walletID, f.assetID, row.ChainTransactionID)
		if row.ID != want {
			t.Errorf("id = %q, want %q", row.ID, want)
		}
		if seen[row.ID] {
			t.Errorf("id %q appears twice; AdminForth would render one row for both", row.ID)
		}
		seen[row.ID] = true
	}
}

// TestVersionTwelvesRollbackRefusesToDestroyMoneyEvidence proves migration 12's
// own copy of the emptiness guard, not the class.
//
// TestTheBaselineTeardownRefusesToDestroyMoneyEvidence runs every down at or
// above version 8 in ONE transaction, so version 11's identical guard fires
// whether or not 12 carries one — 12's copy could be missing entirely and that
// test would still be green. A real rollback is not one transaction: `migrate
// down 1` runs THIS file alone, commits, and stops. So this runs THIS file
// alone.
//
// The other half — that an EMPTY database still tears down, so the guard is not
// simply refusing everything — is scripts/migrations/prove-reversible.sh, whose
// phase 2 takes a fresh install all the way down through this file.
func TestVersionTwelvesRollbackRefusesToDestroyMoneyEvidence(t *testing.T) {
	t.Cleanup(startPostgres(t))
	address := "TBalanceViewRollbackWalletAddress1"
	f := seedBalanceFixture(t, "tron", "2b6653dc", address)
	f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, "5")

	err := f.db.Transaction(func(tx *gorm.DB) error {
		return tx.Exec(testutil.ConcatenatedDownMigrationsFrom(t, 12)).Error
	})
	requireSQLState(t, err, "55000", "version 12 rollback over a populated database")
	if err != nil && !strings.Contains(err.Error(), "refusing to roll back the v1 baseline") {
		t.Errorf("rollback error = %v, want the v1 baseline evidence refusal", err)
	}

	// A refusal that still dropped a view would be worse than no guard: the
	// operator reads "refused" and believes nothing happened.
	for _, view := range []string{"wallet_asset_balances", "wallet_transactions"} {
		var exists bool
		if err := f.db.Raw(
			`SELECT to_regclass('public.' || ?) IS NOT NULL`, view,
		).Scan(&exists).Error; err != nil {
			t.Fatal(err)
		}
		if !exists {
			t.Errorf("the refused rollback dropped public.%s anyway", view)
		}
	}
}

// TestVersionTwelvesDownRestoresVersionElevensViewVerbatim closes a hole nothing
// else covers.
//
// Version 12 replaces wallet_asset_balances, so its down has to put version 11's
// back. It looks as though scripts/migrations/prove-reversible.sh phase 4 checks
// that — it runs down-one, up-one and diffs pg_dump — but up-one is version 12,
// which drops and recreates the view, so the down's body never reaches the dump.
// Measured, not assumed: a deliberately wrong body here passed all four phases.
// What phase 2 really proves is only that SOME view of that name survives, since
// version 11's own down then drops it without IF EXISTS.
//
// So this compares the text. An operator who rolls back to version 11 must get
// the view version 11 installed, not a paraphrase of it, and 12's file is the
// only place that promise lives.
func TestVersionTwelvesDownRestoresVersionElevensViewVerbatim(t *testing.T) {
	eleven := balanceViewDeclaration(t, "11_operator_console_reads_wallet_asset_balances.up.sql")
	twelve := balanceViewDeclaration(t, "12_wallet_balances_report_chain_time_and_transactions.down.sql")

	if eleven != twelve {
		t.Errorf("version 12's down does not restore version 11's view verbatim.\n"+
			"version 11 installed:\n%s\n\nversion 12's down restores:\n%s", eleven, twelve)
	}
}

// TestVersionFifteensDownRestoresVersionTwelvesViewVerbatim is the same check one
// version up. Version 15 adds coin_code to wallet_asset_balances, so its down has
// to put version 12's view back, and prove-reversible.sh is blind to the body for
// exactly the reason stated above: its phase 4 reapplies version 15, which drops
// and recreates the view before the dump it diffs is taken.
func TestVersionFifteensDownRestoresVersionTwelvesViewVerbatim(t *testing.T) {
	twelve := balanceViewDeclaration(t, "12_wallet_balances_report_chain_time_and_transactions.up.sql")
	fifteen := balanceViewDeclaration(t, "15_wallet_balances_carry_their_coin_code.down.sql")

	if twelve != fifteen {
		t.Errorf("version 15's down does not restore version 12's view verbatim.\n"+
			"version 12 installed:\n%s\n\nversion 15's down restores:\n%s", twelve, fifteen)
	}
}

// balanceViewDeclaration is one migration file's wallet_asset_balances
// declaration as text: CREATE VIEW through the GRANT that makes it readable.
// The two are taken together because splitting them would let a down restore the
// view and silently leave the console unable to select from it.
func balanceViewDeclaration(t *testing.T, name string) string {
	t.Helper()
	const view = "CREATE VIEW public.wallet_asset_balances AS"
	const grant = "GRANT SELECT ON TABLE public.wallet_asset_balances TO fiatless_admin;"

	body, err := os.ReadFile(filepath.Join(testutil.MigrationsDir(t), name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	start := strings.Index(string(body), view)
	end := strings.Index(string(body), grant)
	if start < 0 || end < start {
		t.Fatalf("%s: no %q ... %q block; a down that replaces this view must restore both",
			name, view, grant)
	}
	return string(body)[start : end+len(grant)]
}

// TestTheBalanceViewNamesTheCoinItIsDenominatedIn pins migration 15's column.
//
// The console values a wallet in USD by joining each balance to the rates API,
// which is keyed by coins.code. Before version 15 the view exposed only symbol,
// and a symbol is not a key: coins.symbol carries no uniqueness constraint, and
// a join on it can price a balance at another asset's rate and report the answer
// as a number. The fixture's coin deliberately has a code and a symbol that are
// different strings, so a view reporting the symbol under this name fails here.
func TestTheBalanceViewNamesTheCoinItIsDenominatedIn(t *testing.T) {
	t.Cleanup(startPostgres(t))

	address := "TBalanceViewCoinCodeWallet99999999"
	f := seedBalanceFixture(t, "tron", "2b6653dc", address)
	f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, "7")

	row, rows := f.read(t)
	if rows != 1 {
		t.Fatalf("rows = %d, want 1", rows)
	}
	// The positive control comes first: without it a view answering NULL for
	// every row would satisfy the inequality below and pass.
	if row.CoinCode != f.coinCode {
		t.Errorf("coin_code = %q, want %q: the console cannot join this balance "+
			"to a USD rate without the coin's own code", row.CoinCode, f.coinCode)
	}
	if row.Symbol != f.coinSymbol {
		t.Errorf("symbol = %q, want %q", row.Symbol, f.coinSymbol)
	}
	if row.CoinCode == row.Symbol {
		t.Errorf("coin_code and symbol are both %q; this view is reporting the "+
			"display symbol as the join key", row.CoinCode)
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
		if listed := f.transactions(t); len(listed) != 1 {
			t.Errorf("wallet_transactions rows = %d, want 1: the list does not fold "+
				"what the balance folds, so the count links to an empty page", len(listed))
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
		if listed := f.transactions(t); len(listed) != 1 {
			t.Errorf("wallet_transactions rows = %d, want 1: a folded base58 predicate "+
				"listed another account's transaction on this wallet's page", len(listed))
		}
	})
}

// TestTheConsoleReadsTheViewAndNotTheMoneyTables is the privilege half of
// migrations 11 and 12.
//
// The views exist so fiatless_admin never needs SELECT on chain_effects. Both
// facts have to hold at once: granting the views while the raw tables stayed
// open would be pointless, and closing the raw tables while a view was
// unreadable would leave the console with no balance at all. A view runs with
// its owner's privileges, which is what makes the pair possible.
func TestTheConsoleReadsTheViewAndNotTheMoneyTables(t *testing.T) {
	t.Cleanup(startPostgres(t))
	address := "TBalanceViewConsoleWalletAddress12"
	f := seedBalanceFixture(t, "tron", "2b6653dc", address)
	f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, "77")

	testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(adminDB *gorm.DB) {
		var confirmed string
		var transactions int64
		if err := adminDB.Raw(`
			SELECT trim_scale(confirmed_amount)::text, transaction_count
			  FROM wallet_asset_balances WHERE wallet_id = ?`, f.walletID,
		).Row().Scan(&confirmed, &transactions); err != nil {
			t.Fatalf("fiatless_admin SELECT on wallet_asset_balances: %v", err)
		}
		if confirmed != "77" || transactions != 1 {
			t.Errorf("as fiatless_admin: confirmed_amount = %s, transaction_count = %d; want 77 and 1",
				confirmed, transactions)
		}

		// The count is only useful if the click behind it works as the same role.
		var listed, amount string
		if err := adminDB.Raw(`
			SELECT id, trim_scale(wallet_amount)::text
			  FROM wallet_transactions WHERE wallet_id = ? AND chain_asset_id = ?`,
			f.walletID, f.assetID,
		).Row().Scan(&listed, &amount); err != nil {
			t.Fatalf("fiatless_admin SELECT on wallet_transactions: %v", err)
		}
		if amount != "77" {
			t.Errorf("wallet_amount as fiatless_admin = %s, want 77", amount)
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
