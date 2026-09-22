package schemaupgrade

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A main wallet reports wallet_meta's status; a deposit wallet its own, even under a completed root.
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
			id, blockchain_id, wallet_id, external_id,
			requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, next_attempt_at,
			completed_at, requested_by
		) VALUES (?, ?, ?, ?,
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

	// A derived wallet that is neither: nothing tracks it, and it must not borrow the root's status.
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

// The positive control proves the refusal is the trigger's, not a misspelled column's.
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

	// With its asset snapshot: a deferred trigger refuses a job without one, a different guard.
	insert := func(walletID uuid.UUID) error {
		return f.db.Transaction(func(tx *gorm.DB) error {
			jobID := uuid.New()
			if err := tx.Exec(`
				INSERT INTO history_backfill_jobs (
					id, wallet_id, blockchain_id, job_protocol, deposit_wallet_id,
					provider, stream, generation, frozen_upper_boundary, boundary_captured_at,
					opaque_cursor, allowlist_revision, status, max_attempts, next_attempt_at
				) VALUES (?, ?, ?, 1, NULL, 'tronscan', 'tron_history', 1,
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
		t.Fatalf("a main-wallet history job with no deposit wallet was refused: %v", err)
	}
	requireSQLState(t, insert(strayID), "23503",
		"a history job with no deposit wallet for a wallet that is not the main wallet")
}

// prove-reversible cannot see this: its up-one re-applies this version before the dump.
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

// From the signature on: the two files differ in CREATE vs CREATE OR REPLACE.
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

// Balanced parens, so a CREATE TABLE's trailing comma and an ALTER TABLE's semicolon both drop out.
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
