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

// Effects carry a NULL wallet_id on purpose, as the treasury's do: the views must match on address.
type balanceFixture struct {
	db            *gorm.DB
	blockchainID  uuid.UUID
	assetID       uuid.UUID
	walletID      uuid.UUID
	walletAddress string
	// Deliberately different, so a view reporting the wrong column cannot pass.
	coinCode      string
	coinSymbol    string
	policyID      uuid.UUID
	policyVersion int64
	revision      int64
	seq           int
}

// 2, not 1: ck_chain_transactions_confirmation_state needs 0 < current < required for 'confirming'.
const requiredConfirmations = 2

// Months before confirmed_at (now()), so a view reading confirmed_at instead of event_time fails.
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

// blockTime is rendered by Postgres, not formatted in Go, to compare like with like.
type seededEffect struct {
	transactionID uuid.UUID
	eventID       uuid.UUID
	blockTime     string
}

// Snapshot columns follow txState: three CHECKs on chain_transactions each pin part of it.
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

	// Block time grows with the sequence, so the last effect seeded is the latest.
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

// A second effect on one transaction: what tells a transaction count from an effect-row count.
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
	// "" is the view's NULL: a wallet nothing tracks.
	HistoryStatus   string
	HistoryComplete bool
}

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

	// Selecting these is itself the check that the view still exposes them (42703 otherwise).
	Mode         string
	Current      int64
	Required     int64
	Remaining    int64
	Progress     int64
	ScannerStale bool
	CurrentPhase string
	TargetPhase  string
}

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

// Excluded rows carry far larger amounts, so a leaking filter cannot hit the expected total by accident.
func TestTheBalanceViewCountsOnlyConfirmedCanonicalEffects(t *testing.T) {
	t.Cleanup(startPostgres(t))
	address := "TBalanceViewDepositWalletAddress11"
	f := seedBalanceFixture(t, "tron", "2b6653dc", address)

	// Counted. The fee shares the transfer's transaction, as on chain.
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
	// Seeded last, so it has the latest block time, which last_activity_at must skip.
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
	if row.TransactionCount != 6 {
		t.Errorf("transaction_count = %d, want 6; 7 would be a count of effect rows", row.TransactionCount)
	}
	if row.LastActivity == reverted.blockTime {
		t.Errorf("last_activity_at = %s, which is the REVERTED transaction's block: "+
			"a wallet's last activity cannot be a block that undid itself", row.LastActivity)
	}
}

func TestTheBalanceViewReportsBlockTimeAndNotConfirmationTime(t *testing.T) {
	t.Cleanup(startPostgres(t))
	address := "TBalanceViewBlockTimeWalletAddr123"
	f := seedBalanceFixture(t, "tron", "2b6653dc", address)

	f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, "11")
	latest := f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, "13")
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

// One signed row per transaction: a transfer and its fee collapse into one amount.
func TestWalletTransactionsListsOneSignedRowPerTransaction(t *testing.T) {
	t.Cleanup(startPostgres(t))
	address := "TWalletTransactionsWalletAddr45678"
	f := seedBalanceFixture(t, "tron", "2b6653dc", address)

	credit := f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, "1032.731")
	f.effectOn(t, credit, 1, "fee", address, "-0.9")
	debit := f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, "-1031.1015")
	// Still confirming: the list has no state filter on purpose, so this row must appear.
	pending := f.effect(t, "confirming", "canonical", "provisional", "balance_delta", address, "5")
	// Another account on the same chain and asset: only the address predicate keeps it out.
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

	// Only the confirming row can tell a real column from a constant.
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

	// AdminForth keys rows by id; the console's filter relies on the wallet:asset:transaction form.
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

// A reorg orphans events: a re-inclusion at another key keeps the old one beside the live one, and a reverted
// transaction has only orphaned ones. Both stay listed; only live events count.
func TestWalletTransactionsCountOnlyNonOrphanedEvents(t *testing.T) {
	t.Cleanup(startPostgres(t))
	address := "TWalletTransactionsOrphanAddr12345"
	f := seedBalanceFixture(t, "tron", "2b6653dc", address)

	reincluded := f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, "10")
	firstInclusion := seededEffect{transactionID: reincluded.transactionID, eventID: uuid.New()}
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, chain_transaction_id, event_key, tx_id, event_kind,
			source, status, finality, allowlist_revision, event_time
		) SELECT ?, blockchain_id, chain_transaction_id, event_key || ':first', tx_id, event_kind,
		         source, 'orphaned', 'provisional', allowlist_revision, event_time
		    FROM chain_events WHERE id = ?`, firstInclusion.eventID, reincluded.eventID)
	f.effectOn(t, firstInclusion, 0, "balance_delta", address, "10")
	reverted := f.effect(t, "reverted", "orphaned", "provisional", "balance_delta", address, "7")

	var rows []struct {
		ChainTransactionID string `gorm:"column:chain_transaction_id"`
		Amount             string `gorm:"column:amount"`
	}
	if err := f.db.Raw(`
		SELECT chain_transaction_id::text AS chain_transaction_id,
		       COALESCE(trim_scale(wallet_amount)::text, 'NULL') AS amount
		  FROM wallet_transactions WHERE wallet_id = ? ORDER BY event_time`, f.walletID).Scan(&rows).Error; err != nil {
		t.Fatalf("read wallet_transactions: %v", err)
	}
	if len(rows) != 2 || rows[0].ChainTransactionID != reincluded.transactionID.String() ||
		rows[1].ChainTransactionID != reverted.transactionID.String() {
		t.Fatalf("wallet_transactions = %+v, want the re-included and the reverted transaction", rows)
	}
	if rows[0].Amount != "10" {
		t.Errorf("re-included wallet_amount = %s, want 10: the orphaned first inclusion counted", rows[0].Amount)
	}
	if rows[1].Amount != "0" {
		t.Errorf("reverted wallet_amount = %s, want 0: a reverted transaction moves nothing", rows[1].Amount)
	}
}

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

// prove-reversible cannot see this: its up-one recreates the view before the dump.
func TestVersionTwelvesDownRestoresVersionElevensViewVerbatim(t *testing.T) {
	eleven := balanceViewDeclaration(t, "11_operator_console_reads_wallet_asset_balances.up.sql")
	twelve := balanceViewDeclaration(t, "12_wallet_balances_report_chain_time_and_transactions.down.sql")

	if eleven != twelve {
		t.Errorf("version 12's down does not restore version 11's view verbatim.\n"+
			"version 11 installed:\n%s\n\nversion 12's down restores:\n%s", eleven, twelve)
	}
}

func TestVersionFifteensDownRestoresVersionTwelvesViewVerbatim(t *testing.T) {
	twelve := balanceViewDeclaration(t, "12_wallet_balances_report_chain_time_and_transactions.up.sql")
	fifteen := balanceViewDeclaration(t, "15_wallet_balances_carry_their_coin_code.down.sql")

	if twelve != fifteen {
		t.Errorf("version 15's down does not restore version 12's view verbatim.\n"+
			"version 12 installed:\n%s\n\nversion 15's down restores:\n%s", twelve, fifteen)
	}
}

// CREATE VIEW through its GRANT: a down restoring one without the other leaves the console blind.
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

// The rates join needs coins.code: coins.symbol is not unique, so it could price at another asset's rate.
func TestTheBalanceViewNamesTheCoinItIsDenominatedIn(t *testing.T) {
	t.Cleanup(startPostgres(t))

	address := "TBalanceViewCoinCodeWallet99999999"
	f := seedBalanceFixture(t, "tron", "2b6653dc", address)
	f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, "7")

	row, rows := f.read(t)
	if rows != 1 {
		t.Fatalf("rows = %d, want 1", rows)
	}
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

// EVM stores checksummed addresses but emits lowercase effects; on base58 chains case is identity.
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
		f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, "42")
		// This address lowercased is a different Tron account, not another spelling.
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

// The views run with their owner's privileges, so the console reads them without the money tables.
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

		for _, relation := range []string{
			"chain_effects", "chain_events", "chain_assets", "chain_runtime_identities",
		} {
			var count int64
			err := adminDB.Raw(`SELECT count(*) FROM ` + relation).Scan(&count).Error
			requireSQLState(t, err, "42501", "fiatless_admin SELECT on "+relation)
		}
	})
}
