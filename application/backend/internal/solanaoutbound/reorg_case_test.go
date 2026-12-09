package solanaoutbound

import (
	"context"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The scanner's rollback of the payout's included transaction: the reorg case opens and freezes the accounts.
func (f *fixture) reorgOut(t *testing.T, txHash string) {
	t.Helper()
	var landedID uuid.UUID
	if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		f.blockchainID, txHash).Row().Scan(&landedID); err != nil {
		t.Fatalf("load the payout transaction: %v", err)
	}
	processor, err := confirmationworker.NewProcessor(f.db, "solana-reorg")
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
			 WHERE id = ?`, now, now, now, landedID).Error; err != nil {
			return err
		}
		if err := processor.ReverseReorgTx(context.Background(), tx, landedID, now); err != nil {
			return err
		}
		return tx.Exec(`UPDATE chain_events SET status = 'orphaned', updated_at = ?
			WHERE chain_transaction_id = ?`, now, landedID).Error
	}); err != nil {
		t.Fatalf("project the reorg: %v", err)
	}
	if got := f.reorgCase(t); got != "open frozen=1" {
		t.Fatalf("after the reorg the case is %q, want open with the SOL account frozen", got)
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
func TestASolanaPayoutReorgedOutEndsItsReorgCaseWithItsAbsenceProof(t *testing.T) {
	for _, test := range []struct {
		name, spent, withdrawal, reorgCase string
	}{
		{"with attempts left", "", "queued",
			"resolved blockhash_expired_without_inclusion by worker:recovery frozen=0"},
		{"with no attempts left", "spent", "failed",
			"resolved attempts_exhausted by worker:recovery frozen=0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)
			prepared := f.accepted(t, 100_000, 100_100)
			if test.spent != "" {
				f.spendAttempts(t)
			}
			f.observeInclusion(t, prepared.TxHash, prepared.FeeLamports)
			f.reorgOut(t, prepared.TxHash)

			f.recordIngestedHeight(t, pastExpiry)
			if err := f.recoverAsRuntime(t, pastExpiry); err != nil {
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
