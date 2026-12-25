package evmoutbound

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// reorgOutPayout is the scanner's rollback of the payout's landed transaction, as reverseCanonicalOutbound does it.
func reorgOutPayout(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, txHash string) {
	t.Helper()
	var landed struct {
		ID       uuid.UUID `gorm:"column:id"`
		BlockID  uuid.UUID `gorm:"column:inclusion_block_id"`
		Position int64     `gorm:"column:inclusion_position"`
		Hash     string    `gorm:"column:inclusion_block_hash"`
	}
	if err := db.Raw(`SELECT id, inclusion_block_id, inclusion_position, inclusion_block_hash
		FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`, blockchainID, txHash).
		Scan(&landed).Error; err != nil || landed.ID == uuid.Nil {
		t.Fatalf("load the landed payout transaction: %v", err)
	}
	// The live scanner writes a detected transaction's events canonical, finality provisional.
	testutil.MustExec(t, db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'evm_transaction_fee', 'node', 'canonical', 'provisional', 1,
			now(), now(), now())`,
		uuid.New(), blockchainID, landed.BlockID, landed.Position, landed.Hash, landed.ID,
		"evm:"+txHash+":fee", txHash)
	processor, err := confirmationworker.NewProcessor(db, "reorg-test")
	if err != nil {
		t.Fatal(err)
	}
	now := databaseTime(t, db)
	if err := db.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&models.ChainTransaction{}).Where("id = ? AND state <> 'reverted'", landed.ID).
			Updates(map[string]any{
				"state":              models.ChainTransactionStateReverted,
				"inclusion_block_id": nil, "inclusion_position": nil, "inclusion_block_hash": nil,
				"current_confirmation_count": int64(0), "remaining_confirmation_count": int64(1),
				"progress_percent": int16(0), "required_position": nil, "processed_position": nil,
				"confirmation_calculated_at": now, "scanner_stale": true, "scanner_lag": nil,
				"reverted_at": now, "updated_at": now,
			})
		if result.Error != nil || result.RowsAffected != 1 {
			return fmt.Errorf("revert the payout transaction: rows=%d err=%v", result.RowsAffected, result.Error)
		}
		if err := processor.ReverseReorgTx(t.Context(), tx, landed.ID, now); err != nil {
			return err
		}
		return tx.Model(&models.ChainEvent{}).Where("chain_transaction_id = ?", landed.ID).
			Updates(map[string]any{"status": models.ChainEventStatusOrphaned,
				"finality": models.ChainFinalityProvisional, "updated_at": now}).Error
	}); err != nil {
		t.Fatalf("project the reorg: %v", err)
	}
}

type reorgedPayout struct {
	Withdrawal string `gorm:"column:withdrawal_status"`
	Allocation string `gorm:"column:allocation_status"`
	Holds      int64  `gorm:"column:holds"`
	Books      string `gorm:"-"`
	Nonces     int64  `gorm:"column:nonces"`
}

func loadReorgedPayout(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) reorgedPayout {
	t.Helper()
	var state reorgedPayout
	if err := db.Raw(`
		SELECT w.status AS withdrawal_status, a.status AS allocation_status,
		       (SELECT count(*) FROM withdrawal_reservations r
		         WHERE r.withdrawal_id = w.id AND r.status = 'active') AS holds,
		       (SELECT count(*) FROM evm_nonce_allocations n WHERE n.blockchain_id = w.blockchain_id) AS nonces
		  FROM withdrawals w JOIN evm_nonce_allocations a ON a.withdrawal_id = w.id WHERE w.id = ?`,
		withdrawalID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	state.Books = reorgedBooks(t, db, withdrawalID)
	return state
}

// A reorg takes the block of a payout settlement already linked; the node lost the bytes. They go out again as
// they would one step earlier, while the payout was still broadcast: the same nonce cannot pay twice.
func TestAReorgedOutConfirmingPayoutIsSentAgainByteForByte(t *testing.T) {
	t.Parallel()
	for _, linked := range []bool{false, true} {
		for _, taken := range []bool{false, true} {
			t.Run(fmt.Sprintf("linked=%t/nonce_taken=%t", linked, taken), func(t *testing.T) {
				fixture, prepared, signed := evictedPayoutFixture(t)
				landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, prepared.TxHash, "detected")
				want := "broadcast"
				if linked {
					if result, err := fixture.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement"); err != nil ||
						!result.Linked {
						t.Fatalf("link the detected payout: %+v %v", result, err)
					}
					want = "confirming"
				}
				reorgOutPayout(t, fixture.db, fixture.blockchainID, prepared.TxHash)

				node := evictionNode(signed)
				node.header = underCap(signed)
				if taken {
					node.canonicalNonce = signed.Nonce() + 1
				}
				asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
					worker.retryDelay = time.Microsecond
					if err := worker.ReconcileNext(t.Context()); err != nil {
						t.Fatalf("reconcile the reorged payout: %v", err)
					}
				})
				wantSent := 1
				if taken {
					wantSent = 0
				}
				if len(node.sent) != wantSent {
					t.Fatalf("sent %d times, want %d", len(node.sent), wantSent)
				}
				for _, wire := range node.sent {
					if !bytes.Equal(wire, prepared.SignedTransactionBytes()) {
						t.Fatal("the resend was not the persisted bytes")
					}
				}
				if state := loadReorgedPayout(t, fixture.db, prepared.WithdrawalID); state.Withdrawal != want ||
					state.Allocation != "broadcast" || state.Holds != 2 || state.Nonces != 1 {
					t.Fatalf("the resend moved the payout: %+v", state)
				}
				flags := loadPayoutFlags(t, fixture.db, prepared.WithdrawalID)
				if taken != (len(flags) == 1 && flags[0].Reason == consumedPayoutCode &&
					flags[0].Status == "operator_attention") || len(flags) > 1 {
					t.Fatalf("flags %+v, want a consumed-nonce flag only when another transaction took the nonce", flags)
				}
			})
		}
	}
}
