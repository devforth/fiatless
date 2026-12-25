package solanaoutbound

import (
	"context"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The scanner's rollback of the payout's included transaction.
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
}

// A reorged-out payout is requeued by its absence proof alone, and failed by it once no attempt is left.
func TestASolanaPayoutReorgedOutIsReleasedByItsAbsenceProof(t *testing.T) {
	for _, test := range []struct {
		name, spent, withdrawal string
	}{
		{"with attempts left", "", "queued"},
		{"with no attempts left", "spent", "failed"},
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
		})
	}
}
