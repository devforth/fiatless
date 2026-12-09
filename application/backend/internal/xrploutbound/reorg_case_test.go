package xrploutbound

import (
	"context"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The scanner's rollback of the payout's validated transaction: the reorg case opens and freezes the accounts.
func (f *fixture) reorgOut(t *testing.T, txHash string) {
	t.Helper()
	var landed struct {
		ID       uuid.UUID `gorm:"column:id"`
		BlockID  uuid.UUID `gorm:"column:inclusion_block_id"`
		Position int64     `gorm:"column:inclusion_position"`
		Hash     string    `gorm:"column:inclusion_block_hash"`
	}
	if err := f.db.Raw(`SELECT id, inclusion_block_id, inclusion_position, inclusion_block_hash
		FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`, f.blockchainID, txHash).
		Scan(&landed).Error; err != nil || landed.ID == uuid.Nil {
		t.Fatalf("load the payout transaction: %v", err)
	}
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'xrpl_transaction_fee', 'node', 'canonical', 'finalized', 1,
			now(), now(), now())`,
		uuid.New(), f.blockchainID, landed.BlockID, landed.Position, landed.Hash, landed.ID,
		"xrpl:"+txHash+":fee", txHash)
	processor, err := confirmationworker.NewProcessor(f.db, "xrpl-reorg")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		var now time.Time
		if err := tx.Raw(`SELECT CURRENT_TIMESTAMP`).Scan(&now).Error; err != nil {
			return err
		}
		if err := tx.Exec(`
			UPDATE chain_transactions
			   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL,
			       inclusion_block_hash = NULL, current_confirmation_count = 0,
			       remaining_confirmation_count = required_confirmation_count, progress_percent = 0,
			       scanner_stale = true, confirmation_calculated_at = ?, reverted_at = ?, updated_at = ?
			 WHERE id = ?`, now, now, now, landed.ID).Error; err != nil {
			return err
		}
		if err := processor.ReverseReorgTx(context.Background(), tx, landed.ID, now); err != nil {
			return err
		}
		return tx.Exec(`UPDATE chain_events SET status = 'orphaned', updated_at = ?
			WHERE chain_transaction_id = ?`, now, landed.ID).Error
	}); err != nil {
		t.Fatalf("project the reorg: %v", err)
	}
	if got := f.reorgCase(t); got != "open frozen=1" {
		t.Fatalf("after the reorg the case is %q, want open with the XRP account frozen", got)
	}
}

// The case's status, why it ended and who ended it, and the network's frozen accounts.
func (f *fixture) reorgCase(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `
		SELECT c.status
		    || COALESCE(' ' || c.superseded_reason_code || ' by ' || audit.actor_type || ':' || audit.actor_id, '')
		    || ' frozen=' || (SELECT count(*) FROM ledger_accounts AS account
		                       WHERE account.blockchain_id = c.blockchain_id AND account.status = 'frozen')
		  FROM outbound_canonical_reorg_cases AS c
		  LEFT JOIN audit_events AS audit ON audit.action = 'withdrawal.canonical_reorg_superseded'
		       AND audit.target_id = c.withdrawal_id::text AND audit.metadata ->> 'case_id' = c.id::text
		 WHERE c.withdrawal_id = ?`, f.withdrawalID)
}

// The absence proof that requeues or fails a reorged-out payout ends its reorg case in the same transaction.
func TestAnXRPLPayoutReorgedOutEndsItsReorgCaseWithItsAbsenceProof(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		spent      bool
		withdrawal string
		reorgCase  string
	}{
		{"with attempts left", false, "queued",
			"resolved ledger_window_closed_without_inclusion by worker:recovery-1 frozen=0"},
		{"with no attempts left", true, "failed",
			"resolved attempts_exhausted by worker:recovery-1 frozen=0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)
			prepared := f.broadcastAccepted(t)
			if test.spent {
				mustExec(t, f.db, `UPDATE withdrawals SET max_attempts = attempt_count,
					updated_at = clock_timestamp() WHERE id = ?`, f.withdrawalID)
			}
			f.observeOutcomeAt(t, prepared.TxHash, 12, true, 1008)
			f.reorgOut(t, prepared.TxHash)

			f.ingestThrough(t, closedAfter(1020))
			if err := f.recoverAsRuntime(t); err != nil {
				t.Fatalf("recover the reorged-out payout: %v", err)
			}
			if got := f.status(t); got != test.withdrawal {
				t.Fatalf("withdrawal is %s, want %s", got, test.withdrawal)
			}
			if got := f.reorgCase(t); got != test.reorgCase {
				t.Fatalf("the reorg case is %q, want %q", got, test.reorgCase)
			}
		})
	}
}
