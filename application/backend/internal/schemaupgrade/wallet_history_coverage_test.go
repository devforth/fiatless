package schemaupgrade

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// TestTheBalanceViewSaysWhetherTheHistoryBehindItIsComplete pins migration
// 17's coverage columns.
//
// The owner read 37,909 TRX on a treasury holding 5,625: the address is
// wallet_meta.main_wallet, not a deposit wallet, so nothing had ever walked
// its history, and the view summed the fragment it had with no statement of
// what it covered. The fixture's wallet is exactly that shape -- the index-0
// row whose address is main_wallet, with no deposit_wallets row -- and the
// view has to call it incomplete until wallet_meta says otherwise. A deposit
// wallet answers with its own status, and a deposit wallet's own 'pending'
// wins over a completed wallet_meta: the mutant that reads the two the other
// way round, or ORs them, passes the first two cases and fails the third.
func TestTheBalanceViewSaysWhetherTheHistoryBehindItIsComplete(t *testing.T) {
	t.Cleanup(startPostgres(t))
	treasury := "TBalanceViewTreasuryMainWalletAddr1"
	f := seedBalanceFixture(t, "tron", "2b6653dc", treasury)
	f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", treasury, "5")

	// The treasury, never walked: wallet_meta starts at 'pending'.
	row, rows := f.read(t)
	if rows != 1 {
		t.Fatalf("rows = %d, want 1", rows)
	}
	if row.HistoryComplete || row.HistoryStatus != "pending" || row.Confirmed != "5" {
		t.Errorf("never-walked treasury = %+v, want history_complete=false, status 'pending', 5 confirmed", row)
	}

	// A deposit wallet beneath the same custody root, with a completed history.
	depositAddress := "TBalanceViewDepositUnderTheSameRoot"
	depositID := uuid.New()
	var metaID uuid.UUID
	if err := f.db.Raw(`SELECT meta_id FROM wallets WHERE id = ?`, f.walletID).Row().Scan(&metaID); err != nil {
		t.Fatalf("read the custody root: %v", err)
	}
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, index, derivation_path)
		VALUES (?, ?, ?, 1, 'm/44h/0h/0h/0/1')`, depositID, depositAddress, metaID)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, project_id, blockchain_id, wallet_id, external_id,
			requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, next_attempt_at,
			completed_at, requested_by
		) VALUES (?, '00000000-0000-0000-0000-000000000001', ?, ?, ?,
			'tron_base58', 'tron_base58', ?, 'active',
			'completed', now(), NULL, now(), 'wallet history coverage test')`,
		depositID, f.blockchainID, depositID, "coverage-"+depositID.String(), depositAddress)
	f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", depositAddress, "7")

	deposit, rows := f.readWallet(t, depositID)
	if rows != 1 {
		t.Fatalf("deposit wallet rows = %d, want 1; more than one means the deposit join fans out", rows)
	}
	if !deposit.HistoryComplete || deposit.HistoryStatus != "completed" || deposit.Confirmed != "7" {
		t.Errorf("completed deposit wallet = %+v, want history_complete=true, 'completed', 7 confirmed", deposit)
	}

	// The deposit wallet's history goes back to pending while the treasury's
	// completes: each row answers for itself.
	mustExec(t, f.db, `
		UPDATE deposit_wallets SET history_sync_status = 'pending', history_sync_completed_at = NULL
		 WHERE id = ?`, depositID)
	mustExec(t, f.db, `
		UPDATE wallet_meta SET history_sync_status = 'completed', history_sync_completed_at = now()
		 WHERE id = ?`, metaID)
	deposit, _ = f.readWallet(t, depositID)
	if deposit.HistoryComplete || deposit.HistoryStatus != "pending" {
		t.Errorf("pending deposit wallet under a completed root = %+v, want history_complete=false, 'pending'", deposit)
	}
	row, _ = f.read(t)
	if !row.HistoryComplete || row.HistoryStatus != "completed" || row.Confirmed != "5" {
		t.Errorf("walked treasury = %+v, want history_complete=true, 'completed', still 5 confirmed", row)
	}

	// A derived wallet that is neither: no deposit row, not the main wallet.
	// Nothing tracks its history, and the view must not borrow the root's.
	strayAddress := "TBalanceViewStrayDerivedWalletAddr1"
	strayID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, index, derivation_path)
		VALUES (?, ?, ?, 2, 'm/44h/0h/0h/0/2')`, strayID, strayAddress, metaID)
	f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", strayAddress, "11")
	stray, rows := f.readWallet(t, strayID)
	if rows != 1 {
		t.Fatalf("stray wallet rows = %d, want 1", rows)
	}
	if stray.HistoryComplete || stray.HistoryStatus != "" || stray.Confirmed != "11" {
		t.Errorf("untracked wallet = %+v, want history_complete=false, NULL status, 11 confirmed", stray)
	}
}

// TestAHistoryJobWithoutADepositWalletMustBeTheMainWallet is the identity
// trigger's new arm. The positive control comes first: the same INSERT for the
// index-0 wallet is admitted, so the refusal below is the trigger's and not a
// misspelled column's. The SQLSTATE is named for the same reason.
func TestAHistoryJobWithoutADepositWalletMustBeTheMainWallet(t *testing.T) {
	t.Cleanup(startPostgres(t))
	treasury := "TBalanceViewTreasuryForTheTrigger1"
	f := seedBalanceFixture(t, "tron", "2b6653dc", treasury)
	var metaID uuid.UUID
	if err := f.db.Raw(`SELECT meta_id FROM wallets WHERE id = ?`, f.walletID).Row().Scan(&metaID); err != nil {
		t.Fatalf("read the custody root: %v", err)
	}
	strayID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, index, derivation_path)
		VALUES (?, 'TBalanceViewNotTheMainWalletAddr01', ?, 1, 'm/44h/0h/0h/0/1')`, strayID, metaID)

	// The job and its asset snapshot together: a deferred trigger refuses a
	// job with no snapshot at commit, which is a different guard from the one
	// under test and must not be what the negative case trips.
	insert := func(walletID uuid.UUID) error {
		return f.db.Transaction(func(tx *gorm.DB) error {
			jobID := uuid.New()
			if err := tx.Exec(`
				INSERT INTO history_backfill_jobs (
					id, project_id, wallet_id, blockchain_id, job_protocol, deposit_wallet_id,
					provider, stream, generation, frozen_upper_boundary, boundary_captured_at,
					opaque_cursor, allowlist_revision, status, max_attempts, next_attempt_at
				) VALUES (?, NULL, ?, ?, 1, NULL, 'tronscan', 'tron_history', 1,
					'{"position": 1}'::jsonb, now(), '{}'::jsonb, ?, 'pending', 5, now())`,
				jobID, walletID, f.blockchainID, f.revision).Error; err != nil {
				return err
			}
			return tx.Exec(`
				INSERT INTO history_backfill_job_assets (
					history_backfill_job_id, deposit_wallet_id, blockchain_id,
					chain_asset_id, allowlist_revision
				) VALUES (?, NULL, ?, ?, ?)`,
				jobID, f.blockchainID, f.assetID, f.revision).Error
		})
	}
	if err := insert(f.walletID); err != nil {
		t.Fatalf("a main-wallet history job with no deposit wallet and no project was refused: %v", err)
	}
	requireSQLState(t, insert(strayID), "23503",
		"a history job with no deposit wallet for a wallet that is not the main wallet")
}

// TestVersionSeventeensDownRestoresWhatItReplacesVerbatim reads the three
// bodies version 17's down claims to restore and compares each to the file
// that installed it. prove-reversible.sh cannot: its down-one/up-one phase
// ends on THIS version's up, which overwrites all three before the dump.
func TestVersionSeventeensDownRestoresWhatItReplacesVerbatim(t *testing.T) {
	const down = "17_main_wallets_record_their_history_sync.down.sql"
	cases := []struct {
		name, installed string
		extract         func(t *testing.T, file string) string
	}{
		{"wallet_asset_balances view", "15_wallet_balances_carry_their_coin_code.up.sql", balanceViewDeclaration},
		{"enforce_history_backfill_deposit_wallet_identity()", "8_functions_triggers_views_constraints_grants.up.sql", identityTriggerBody},
		{"ck_history_backfill_jobs_protocol", "2_canonical_chain_history_discovery.up.sql", protocolCheckExpression},
	}
	for _, tc := range cases {
		installed := tc.extract(t, tc.installed)
		restored := tc.extract(t, down)
		if installed != restored {
			t.Errorf("version 17's down does not restore %s verbatim.\n%s installed:\n%s\n\nversion 17's down restores:\n%s",
				tc.name, tc.installed, installed, restored)
		}
	}
}

// identityTriggerBody is the trigger function from its signature (after the
// CREATE / CREATE OR REPLACE the two files necessarily differ on) through the
// closing dollar quote, as text.
func identityTriggerBody(t *testing.T, name string) string {
	t.Helper()
	const signature = "FUNCTION public.enforce_history_backfill_deposit_wallet_identity() RETURNS trigger"
	body := migrationText(t, name)
	start := strings.Index(body, signature)
	if start < 0 {
		t.Fatalf("%s: no %q", name, signature)
	}
	end := strings.Index(body[start:], "\n$$;")
	if end < 0 {
		t.Fatalf("%s: the function after %q never closes", name, signature)
	}
	return body[start : start+end+len("\n$$;")]
}

// protocolCheckExpression is the CHECK's balanced-paren expression, so the
// comparison is indifferent to the comma a CREATE TABLE puts after it and the
// semicolon an ALTER TABLE does.
func protocolCheckExpression(t *testing.T, name string) string {
	t.Helper()
	const marker = "CONSTRAINT ck_history_backfill_jobs_protocol CHECK "
	body := migrationText(t, name)
	start := strings.Index(body, marker)
	if start < 0 {
		t.Fatalf("%s: no %q", name, marker)
	}
	depth := 0
	for at := start + len(marker); at < len(body); at++ {
		switch body[at] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return body[start+len(marker) : at+1]
			}
		}
	}
	t.Fatalf("%s: the CHECK after %q never closes", name, marker)
	return ""
}
