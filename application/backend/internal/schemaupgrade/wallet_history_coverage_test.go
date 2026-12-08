package schemaupgrade

import (
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A main wallet reports wallet_meta's status; a deposit wallet its own, even under a completed root.
func TestTheBalanceViewSaysWhetherTheHistoryBehindItIsComplete(t *testing.T) {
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
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		VALUES (?, ?, ?, 1, 'm/44h/0h/0h/0/1')`, depositID, depositAddress, metaID)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, requested_by
		) VALUES (?, ?, ?, ?, 'tron_base58', ?, 'active',
			'completed', now(), 'wallet history coverage test')`,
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
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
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
	treasury := "TBalanceViewTreasuryForTheTrigger1"
	f := seedBalanceFixture(t, "tron", "2b6653dc", treasury)
	var metaID uuid.UUID
	if err := f.db.Raw(`SELECT meta_id FROM wallets WHERE id = ?`, f.walletID).Row().Scan(&metaID); err != nil {
		t.Fatalf("read the custody root: %v", err)
	}
	strayID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		VALUES (?, 'TBalanceViewNotTheMainWalletAddr01', ?, 1, 'm/44h/0h/0h/0/1')`, strayID, metaID)

	// With its asset snapshot: a deferred trigger refuses a job without one, a different guard.
	insert := func(walletID uuid.UUID) error {
		return f.db.Transaction(func(tx *gorm.DB) error {
			jobID := uuid.New()
			if err := tx.Exec(`
				INSERT INTO history_backfill_jobs (
					id, wallet_id, blockchain_id, deposit_wallet_id,
					provider, stream, generation, frozen_upper_boundary,
					opaque_cursor, allowlist_revision, status, max_attempts, next_attempt_at
				) VALUES (?, ?, ?, NULL, 'tronscan', 'tron_history', 1,
					'{"position": 1}'::jsonb, '{}'::jsonb, ?, 'pending', 5, now())`,
				jobID, walletID, f.blockchainID, f.revision).Error; err != nil {
				return err
			}
			return tx.Exec(`
				INSERT INTO history_backfill_job_assets (
					history_backfill_job_id, deposit_wallet_id, blockchain_id,
					chain_asset_id
				) VALUES (?, NULL, ?, ?)`,
				jobID, f.blockchainID, f.assetID).Error
		})
	}
	if err := insert(f.walletID); err != nil {
		t.Fatalf("a main-wallet history job with no deposit wallet was refused: %v", err)
	}
	requireSQLState(t, insert(strayID), "23503",
		"a history job with no deposit wallet for a wallet that is not the main wallet")
}
