package tronoutbound

import (
	"context"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The scanner's rollback of the payout's detected transaction.
func (f adoptionFixture) reorgOut(t *testing.T, txHash string) {
	t.Helper()
	f.includeDetected(t, txHash)
	f.reverse(t, txHash)
}

// A block holds the payout's transaction, not yet confirmed, as the live scanner writes it.
func (f adoptionFixture) includeDetected(t *testing.T, txHash string) {
	t.Helper()
	f.seedDetectedTransaction(t, txHash)
	var landed struct {
		ID       uuid.UUID `gorm:"column:id"`
		BlockID  uuid.UUID `gorm:"column:inclusion_block_id"`
		Position int64     `gorm:"column:inclusion_position"`
		Hash     string    `gorm:"column:inclusion_block_hash"`
	}
	if err := f.db.Raw(`SELECT id, inclusion_block_id, inclusion_position, inclusion_block_hash
		FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`, f.blockchainID, txHash).
		Scan(&landed).Error; err != nil || landed.ID == uuid.Nil {
		t.Fatalf("load the detected payout transaction: %v", err)
	}
	// The live scanner writes a detected transaction's events canonical, finality provisional.
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'tron_transaction_fee', 'node', 'canonical', 'provisional', 1,
			now(), now(), now())`,
		uuid.New(), f.blockchainID, landed.BlockID, landed.Position, landed.Hash, landed.ID,
		"tron:"+txHash+":fee", txHash)
}

// Reverts the landed transaction and projects the reorg in one transaction, as the scanner's rewind does.
func (f adoptionFixture) reverse(t *testing.T, txHash string) {
	t.Helper()
	var landedID uuid.UUID
	if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		f.blockchainID, txHash).Row().Scan(&landedID); err != nil {
		t.Fatalf("load the landed payout transaction: %v", err)
	}
	processor, err := confirmationworker.NewProcessor(f.db, "tron-reorg")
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
			       required_position = NULL, processed_position = NULL, scanner_stale = true, scanner_lag = NULL,
			       confirmation_calculated_at = ?, reverted_at = ?, updated_at = ?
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

func (f adoptionFixture) makeReady(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp()
		WHERE status = 'queued' AND blockchain_id = ?`, f.blockchainID)
}

// The reorg took the payout's block and its window closed: the absence proof requeues it, and it is signed anew.
func TestAPayoutReorgedOutAndExpiredIsSentAgain(t *testing.T) {
	f := newAdoptionFixture(t)
	other := f.seedPayout(t, f.assetID, "1.5")
	f.park(t, other)
	prepared := f.signAccepted(t, 2*time.Second)
	f.reorgOut(t, prepared.TxHash)

	f.waitForExpiry(t, prepared.Expiration)
	f.makeReady(t)
	node := &treasuryNode{trx: plentySun}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.RecoverExpired(context.Background()); err != nil {
			t.Fatalf("recover the reorged-out payout: %v", err)
		}
		f.makeReady(t)
		f.cycle(t, worker, 2)
	})

	if got := f.text(t, `SELECT string_agg(status, ',' ORDER BY created_at) FROM withdrawals
		WHERE blockchain_id = ?`, f.blockchainID); got != "broadcast,broadcast" || node.sent != 2 {
		t.Fatalf("payouts are %s after %d sends, want both sent again", got, node.sent)
	}
	// The merchant is shown the bytes now out, not the dead ones.
	resent := f.text(t, `SELECT tx_hash FROM withdrawals WHERE id = ?`, f.withdrawalID)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := repositories.NewSQLExternalAPIStore(runtime, f.networks(), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		shown, err := store.GetWithdrawal(t.Context(), f.withdrawalID)
		if err != nil || shown.Status != models.WithdrawalStatusBroadcast || shown.TxHash == nil || *shown.TxHash != resent ||
			resent == prepared.TxHash || shown.ChainTransactionID != nil {
			t.Fatalf("the API shows %+v (%v), want broadcast with the resent hash %s and no transaction yet",
				shown, err, resent)
		}
	})
}

// With no attempts left the same proof fails the payout.
func TestAReorgedOutPayoutWithNoAttemptsLeftFails(t *testing.T) {
	f := newAdoptionFixture(t)
	prepared := f.signAccepted(t, 2*time.Second)
	f.spendAttempts(t)
	f.reorgOut(t, prepared.TxHash)
	f.waitForExpiry(t, prepared.Expiration)
	f.recoverAsRuntime(t)

	if got := f.text(t, `SELECT status || ' ' || failure_code FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "failed attempts_exhausted" {
		t.Fatalf("withdrawal = %q, want failed attempts_exhausted", got)
	}
}

// A reorg takes the block of a confirming payout whose bytes can still land: another payout of the asset goes out
// meanwhile, the first waits as broadcast with its holds, and once it lands again it settles once.
func TestATronPayoutAReorgTookSettlesOnceWhenItLandsAgain(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	prepared := f.signAccepted(t, time.Hour)
	f.observeDetected(t, prepared.TxHash, 420_000, true)
	f.settleAsRuntime(t)
	f.reverse(t, prepared.TxHash)
	f.settleAsRuntime(t)
	f.requireStillHeld(t)

	other := f.seedPayout(t, f.assetID, "1.5")
	node := &treasuryNode{trx: plentySun}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) { f.cycle(t, worker, 1) })
	if got := f.text(t, `SELECT status FROM withdrawals WHERE id = ?`, other); got != "broadcast" || node.sent != 1 {
		t.Fatalf("the payout beside the reorged one is %s after %d sends, want it sent", got, node.sent)
	}

	testutil.LandAgain(t, f.db, prepared.TxHash)
	f.settleAsRuntime(t)
	f.settleAsRuntime(t)
	if got := f.text(t, `SELECT status || ' postings=' || (SELECT count(*) FROM ledger_postings WHERE withdrawal_id = w.id)
		FROM withdrawals AS w WHERE id = ?`, f.withdrawalID); got != "confirmed postings=2" {
		t.Fatalf("the payout that landed again is %q, want its amount and its fee charged once", got)
	}
}
