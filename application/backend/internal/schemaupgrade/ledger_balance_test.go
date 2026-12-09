package schemaupgrade

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

type ledgerFixture struct {
	*balanceFixture
	tokenAssetID           uuid.UUID
	nativeAccount, account uuid.UUID
	// Set once a test rolled the schema back below the amount and status trims, where a posting still carries
	// raw_amount and a transaction its confirmation mode.
	raw bool
}

// The raw_amount column and its value, the text of expression, while the schema still has it.
func (f *ledgerFixture) rawAmount(expression string) (column, value string) {
	if !f.raw {
		return "", ""
	}
	return ", raw_amount", ", (" + expression + ")::text"
}

// Two ledger accounts on one Tron network: TRX and a TRC-20, both of six decimals.
func seedLedgerFixture(t *testing.T, treasury string) *ledgerFixture {
	t.Helper()
	f := &ledgerFixture{balanceFixture: seedBalanceFixture(t, "tron", "2b6653dc", treasury), tokenAssetID: uuid.New(),
		nativeAccount: uuid.New(), account: uuid.New()}
	mustExec(t, f.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision,
			state, reason_code
		) SELECT ?, blockchain_id, coin_id, 'tron:trc20:TLedgerBalanceToken000000000000001', 'tron_trc20',
		         'atomic_integer', 6, '{"contract_address": "TLedgerBalanceToken000000000000001"}', registered_revision, 'pending_validation', 'test'
		    FROM chain_assets WHERE id = ?`, f.tokenAssetID, f.assetID)
	mustExec(t, f.db, `
		INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id) VALUES (?, ?, ?), (?, ?, ?)`,
		f.nativeAccount, f.blockchainID, f.assetID, f.account, f.blockchainID, f.tokenAssetID)
	return f
}

type posting struct {
	account uuid.UUID
	// Signed: a debit is negative.
	amount string
	// An adjustment's audit event; the ledger takes one adjustment per account and event.
	audit uuid.UUID
}

// One INSERT of every posting; a duplicate the ledger already holds is skipped, as the confirmation worker's is.
func (f *ledgerFixture) post(t *testing.T, db *gorm.DB, postings ...posting) {
	t.Helper()
	values, args := make([]string, 0, len(postings)), make([]any, 0, 4*len(postings))
	for _, p := range postings {
		values = append(values, "(?::uuid, ?::uuid, ?::numeric, ?::uuid)")
		if p.audit == uuid.Nil {
			p.audit = uuid.New()
		}
		args = append(args, p.account, f.assetFor(p.account), p.amount, p.audit)
	}
	rawColumn, rawValue := f.rawAmount("abs(signed)")
	mustExec(t, db, `
		WITH wanted (account, asset, signed, audit) AS (VALUES `+strings.Join(values, ", ")+`),
		     audited AS (
		         INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		         SELECT DISTINCT audit, 'system', 'ledger-balance-test', 'ledger.adjustment', 'ledger_account',
		                account::text, clock_timestamp()
		           FROM wanted
		         ON CONFLICT (id) DO NOTHING)
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount`+rawColumn+`,
			role, source_type, audit_event_id, created_by, effective_at)
		SELECT gen_random_uuid(), account, ?, asset, CASE WHEN signed < 0 THEN 'debit' ELSE 'credit' END, abs(signed)`+
		rawValue+`, 'adjustment', 'operator_adjustment', audit, 'ledger-balance-test', clock_timestamp()
		  FROM wanted
		ON CONFLICT DO NOTHING`, append(args, f.blockchainID)...)
}

func (f *ledgerFixture) assetFor(account uuid.UUID) uuid.UUID {
	if account == f.nativeAccount {
		return f.assetID
	}
	return f.tokenAssetID
}

// Each account's kept total, trimmed; "-" for none.
func (f *ledgerFixture) totals(t *testing.T) string {
	t.Helper()
	var totals string
	if err := f.db.Raw(`
		SELECT COALESCE((SELECT trim_scale(posted)::text FROM ledger_account_balances
		                  WHERE ledger_account_id = ?), '-') || ' ' ||
		       COALESCE((SELECT trim_scale(posted)::text FROM ledger_account_balances
		                  WHERE ledger_account_id = ?), '-')`,
		f.nativeAccount, f.account).Row().Scan(&totals); err != nil {
		t.Fatalf("read the kept totals: %v", err)
	}
	return totals
}

// The runbook's check: the accounts whose kept total is not the sum of their postings.
func drifted(t *testing.T, db *gorm.DB) []uuid.UUID {
	t.Helper()
	var rows []struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := db.Raw(runbookLedgerSQL(t, "-- Ledger accounts whose posted total")).Scan(&rows).Error; err != nil {
		t.Fatalf("the runbook's check: %v", err)
	}
	accounts := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		accounts = append(accounts, row.ID)
	}
	return accounts
}

// The runbook's SQL block that starts at marker, through the end of its fence: the Lanes and Payouts alert pages hold
// them.
func runbookLedgerSQL(t *testing.T, marker string) string {
	t.Helper()
	var runbook []byte
	for _, page := range []string{"lanes.md", "payouts.md"} {
		text, err := os.ReadFile("../../../frontend/docs-site/operate/alerts/" + page)
		if err != nil {
			t.Fatal(err)
		}
		runbook = append(runbook, text...)
	}
	start := strings.Index(string(runbook), marker)
	block, _, found := strings.Cut(string(runbook)[max(start, 0):], "```")
	if start < 0 || !found {
		t.Fatalf("the runbook has no SQL block starting %q", marker)
	}
	return block
}

func (f *ledgerFixture) requireTotals(t *testing.T, when, want string) {
	t.Helper()
	if got := f.totals(t); got != want {
		t.Fatalf("%s: totals = %s, want %s", when, got, want)
	}
	if accounts := drifted(t, f.db); len(accounts) != 0 {
		t.Fatalf("%s: the runbook's check lists %v", when, accounts)
	}
}

// What the payout gates read by key is the sum of the account's postings, however the postings were written: several
// accounts and directions in one statement, duplicates the ledger skips, many statements in one transaction and a rolled
// back one (two writers at once: bitcoinoutbound, which CI races). Only the postings write it, and the runbook's check
// and repair find and fix totals that drifted.
func TestEachLedgerAccountKeepsTheSumOfItsPostings(t *testing.T) {
	f := seedLedgerFixture(t, "TLedgerBalanceTreasury00000000001")
	duplicate := uuid.New()

	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		f.post(t, runtime, posting{f.nativeAccount, "5", uuid.Nil}, posting{f.account, "7", uuid.Nil},
			posting{f.nativeAccount, "-1.25", uuid.Nil}, posting{f.account, "-0.000001", uuid.Nil})
		f.requireTotals(t, "one statement, two accounts", "3.75 6.999999")

		f.post(t, runtime, posting{f.nativeAccount, "2", duplicate}, posting{f.nativeAccount, "100", duplicate},
			posting{f.account, "1", uuid.Nil})
		f.requireTotals(t, "a statement with a duplicate the ledger skipped", "5.75 7.999999")

		if err := runtime.Transaction(func(tx *gorm.DB) error {
			for range 50 {
				f.post(t, tx, posting{f.nativeAccount, "0.01", uuid.Nil})
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		f.requireTotals(t, "fifty statements in one transaction", "6.25 7.999999")

		rolledBack := errors.New("rolled back")
		if err := runtime.Transaction(func(tx *gorm.DB) error {
			f.post(t, tx, posting{f.nativeAccount, "1000", uuid.Nil}, posting{f.account, "1000", uuid.Nil})
			return rolledBack
		}); !errors.Is(err, rolledBack) {
			t.Fatal(err)
		}
		f.requireTotals(t, "a rolled-back statement", "6.25 7.999999")
	})

	// The application cannot write a total; nor can anything but the postings.
	other := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision,
			state, reason_code
		) SELECT ?, blockchain_id, coin_id, 'tron:trc20:TLedgerBalanceOtherToken0000000002', 'tron_trc20',
		         'atomic_integer', 6, '{"contract_address": "TLedgerBalanceOtherToken0000000002"}', registered_revision, 'pending_validation', 'test'
		    FROM chain_assets WHERE id = ?`, other, f.assetID)
	mustExec(t, f.db, `INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id) VALUES (?, ?, ?)`,
		other, f.blockchainID, other)
	const refused = "a ledger account balance is written only by the postings it sums"
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for name, statement := range map[string]string{
			"insert": `INSERT INTO ledger_account_balances (ledger_account_id, posted) VALUES (?, 1)`,
			"update": `UPDATE ledger_account_balances SET posted = posted + 1
			            WHERE ledger_account_id = ? OR ledger_account_id IS NOT NULL`,
			"delete": `DELETE FROM ledger_account_balances
			            WHERE ledger_account_id = ? OR ledger_account_id IS NOT NULL`,
		} {
			testutil.RequireRefusal(t, runtime.Exec(statement, other).Error, "55000", refused, "the runtime's "+name)
		}
	})
	f.requireTotals(t, "the refused writes", "6.25 7.999999")

	// The check sees totals written past the guard, one of an account with no postings, and the runbook's repair
	// restores both.
	testutil.WithTriggersDisabled(t, f.db, "ledger_account_balances", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE ledger_account_balances SET posted = 1 WHERE ledger_account_id = ?`,
			f.nativeAccount)
		mustExec(t, tx, `INSERT INTO ledger_account_balances (ledger_account_id, posted) VALUES (?, 5)`,
			other)
	})
	byID := func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) }
	want := []uuid.UUID{f.nativeAccount, other}
	slices.SortFunc(want, byID)
	if accounts := slices.SortedFunc(slices.Values(drifted(t, f.db)), byID); !slices.Equal(accounts, want) {
		t.Fatalf("after two totals drifted, the runbook's check lists %v, want the TRX account and the other %v",
			accounts, want)
	}
	mustExec(t, f.db, runbookLedgerSQL(t, "BEGIN;\n    LOCK TABLE public.ledger_postings"))
	f.requireTotals(t, "the runbook's repair", "6.25 7.999999")
}

// The reservation guards read the account's posted total by key, not every posting once per payout (5.6-9.8 s cold at
// 1,000,000 postings): no function sums an account's postings (closing one, disabled in v1, did too), and a payout's
// hold reads none of the account's 2,001 postings whether the total refuses it or covers it.
func TestNoGuardSumsAnAccountsPostings(t *testing.T) {
	f := seedLiveFixture(t)
	var summing []string
	if err := f.db.Raw(`
		SELECT p.proname FROM pg_proc AS p
		 WHERE p.pronamespace = 'public'::regnamespace
		   AND p.prosrc ~* 'sum\s*\([^;]*from\s+(public\.)?ledger_postings[^;]*ledger_account_id\s*='
		 ORDER BY 1`).Scan(&summing).Error; err != nil {
		t.Fatal(err)
	}
	if len(summing) > 0 {
		t.Fatalf("%v sum an account's postings on every call, want its posted total read by key", summing)
	}
	// 5 less 2,000 debits of 0.00225: 0.5, short of the payout's 1.
	mustExec(t, f.db, `
		WITH audit AS (
		    INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		    SELECT gen_random_uuid(), 'system', 'guard-scale-test', 'ledger.adjustment', 'ledger_account', ?,
		           clock_timestamp()
		      FROM generate_series(1, 2000)
		    RETURNING id)
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
			role, source_type, audit_event_id, created_by, effective_at)
		SELECT gen_random_uuid(), ?, ?, ?, 'debit', 0.00225, 'adjustment', 'operator_adjustment', audit.id,
		       'guard-scale-test', clock_timestamp()
		  FROM audit`, f.accountID.String(), f.accountID, f.blockchainID, f.assetID)
	withdrawal := f.signingWithdrawal(t, "guard-scale-test")
	reserve := func() (reserved error, read int64) {
		const reads = `SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0) FROM pg_stat_xact_user_tables
			WHERE relname = 'ledger_postings'`
		var before, after int64
		if err := f.db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Raw(reads).Row().Scan(&before); err != nil {
				return err
			}
			mustExec(t, tx, `SAVEPOINT reserving`)
			if reserved = tx.Exec(`
				INSERT INTO withdrawal_reservations (
					id, withdrawal_id, ledger_account_id, blockchain_id, chain_asset_id, purpose,
					amount, withdrawal_fencing_token, reservation_token, reserved_by
				) VALUES (?, ?, ?, ?, ?, 'principal', 1, 1, ?, 'guard-scale-test')`,
				uuid.New(), withdrawal, f.accountID, f.blockchainID, f.assetID, uuid.New()).Error; reserved != nil {
				mustExec(t, tx, `ROLLBACK TO SAVEPOINT reserving`)
			}
			return tx.Raw(reads).Row().Scan(&after)
		}); err != nil {
			t.Fatalf("reserve the payout: %v", err)
		}
		return reserved, after - before
	}
	reserved, read := reserve()
	testutil.RequireRefusal(t, reserved, "23514", "insufficient confirmed ledger balance for reservation",
		"a payout of 1 from an account that holds 0.5")
	if read != 0 {
		t.Fatalf("a refused hold read %d of the account's postings, want none", read)
	}
	f.adjust(t, f.db, "1", f.adjustmentAudit(t))
	if reserved, read = reserve(); reserved != nil || read != 0 {
		t.Fatalf("a payout of 1 from an account that holds 1.5 = %v after reading %d of its postings, want a hold "+
			"reading none", reserved, read)
	}
}
