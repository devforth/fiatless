package xrploutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The scanner's rollback of the payout's validated transaction.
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
}

// A reorged-out payout is requeued by its absence proof alone, and failed by it once no attempt is left.
func TestAnXRPLPayoutReorgedOutIsReleasedByItsAbsenceProof(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		spent      bool
		withdrawal string
	}{
		{"with attempts left", false, "queued"},
		{"with no attempts left", true, "failed"},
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
		})
	}
}

// While a reorg holds a payout off the chain and its window is open, another payout goes out; once the first lands again
// it settles once.
func TestAnXRPLPayoutAReorgTookSettlesOnceWhenItLandsAgain(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	prepared := f.broadcastAccepted(t)
	f.observeOutcomeAt(t, prepared.TxHash, 12, true, 1008)
	f.reorgOut(t, prepared.TxHash)
	if err := f.settleAsRuntime(t); !errors.Is(err, ErrNothingToSettle) {
		t.Fatalf("settle a payout off the chain: %v, want nothing to settle", err)
	}

	other := f.seedPayout(t, "1.5")
	second, err := f.store.PrepareSignedTransaction(context.Background(), f.claim(t).Lease, f.signer, f.request(8, 1000))
	if err != nil || second.WithdrawalID != other {
		t.Fatalf("sign the payout beside the reorged one: %+v %v", second, err)
	}
	if got := f.status(t) + " holds=" + f.activeHolds(t); got != "broadcast holds=2" {
		t.Fatalf("beside another payout the reorged one is %s, want waiting with its holds", got)
	}

	testutil.LandAgain(t, f.db, prepared.TxHash)
	if err := f.settleAsRuntime(t); err != nil {
		t.Fatalf("settle the payout that landed again: %v", err)
	}
	if err := f.settleAsRuntime(t); !errors.Is(err, ErrNothingToSettle) {
		t.Fatalf("settle it once more: %v, want nothing to settle", err)
	}
	if got := f.scalar(t, `SELECT status || ' postings=' || (SELECT count(*) FROM ledger_postings WHERE withdrawal_id = w.id)
		FROM withdrawals AS w WHERE id = ?`, f.withdrawalID); got != "confirmed postings=2" {
		t.Fatalf("the payout that landed again is %q, want its amount and its fee charged once", got)
	}
}
