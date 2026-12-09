package evmoutbound

import (
	"errors"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The scanner's rollback of the payout's detected transaction: the reorg case opens and freezes the accounts.
func reorgOutDetectedPayout(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, txHash string) {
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
		t.Fatalf("load the payout transaction: %v", err)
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
	processor, err := confirmationworker.NewProcessor(db, "evm-reorg")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		var now time.Time
		if err := tx.Raw(`SELECT CURRENT_TIMESTAMP`).Scan(&now).Error; err != nil {
			return err
		}
		if err := tx.Exec(`
			UPDATE chain_transactions
			   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL,
			       inclusion_block_hash = NULL, current_confirmation_count = 0,
			       remaining_confirmation_count = required_confirmation_count, progress_percent = 0,
			       required_position = NULL, processed_position = NULL, scanner_stale = true,
			       confirmation_calculated_at = ?, reverted_at = ?, updated_at = ?
			 WHERE id = ?`, now, now, now, landed.ID).Error; err != nil {
			return err
		}
		if err := processor.ReverseReorgTx(t.Context(), tx, landed.ID, now); err != nil {
			return err
		}
		return tx.Exec(`UPDATE chain_events SET status = 'orphaned', updated_at = ?
			WHERE chain_transaction_id = ?`, now, landed.ID).Error
	}); err != nil {
		t.Fatalf("project the reorg: %v", err)
	}
}

// The case's status, why it ended and who ended it, and the network's frozen accounts.
func payoutReorgCase(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) string {
	t.Helper()
	var state string
	if err := db.Raw(`
		SELECT c.status
		    || COALESCE(' ' || c.superseded_reason_code || ' by ' || audit.actor_type || ':' || audit.actor_id, '')
		    || ' frozen=' || (SELECT count(*) FROM ledger_accounts AS account
		                       WHERE account.blockchain_id = c.blockchain_id AND account.status = 'frozen')
		  FROM outbound_canonical_reorg_cases AS c
		  LEFT JOIN audit_events AS audit ON audit.action = 'withdrawal.canonical_reorg_superseded'
		       AND audit.target_id = c.withdrawal_id::text AND audit.metadata ->> 'case_id' = c.id::text
		 WHERE c.withdrawal_id = ?`, withdrawalID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

func linkPayout(t *testing.T, fixture preparationFixture) {
	t.Helper()
	if result, err := fixture.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement"); err != nil ||
		!result.Linked {
		t.Fatalf("link the detected payout: %+v %v", result, err)
	}
}

// A reorg took the payout's block and another transaction took its nonce: the door that fails the payout on that
// proof ends its reorg case too, and the payout queued behind it is paid. Linked, the payout is confirming.
func TestTheConsumedNonceDoorEndsTheReorgCaseOfThePayoutItFails(t *testing.T) {
	t.Parallel()
	for _, linked := range []bool{false, true} {
		t.Run(map[bool]string{false: "broadcast", true: "linked"}[linked], func(t *testing.T) {
			fixture, prepared, signed := evictedPayoutFixture(t)
			landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, prepared.TxHash, "detected")
			if linked {
				linkPayout(t, fixture)
			}
			reorgOutDetectedPayout(t, fixture.db, fixture.blockchainID, prepared.TxHash)
			if got := payoutReorgCase(t, fixture.db, prepared.WithdrawalID); got != "open frozen=2" {
				t.Fatalf("after the reorg the case is %q, want open with both accounts frozen", got)
			}
			confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
			reconcilePayouts(t, fixture, consumedNonceNode(signed), 2)
			sinkProofs(t, fixture.db, fixture.blockchainID)

			if _, err := failConsumedPayoutAsRuntime(t, fixture.db,
				consumedPayoutRequest(t, fixture.db, prepared.WithdrawalID)); err != nil {
				t.Fatalf("fail the payout whose nonce was taken: %v", err)
			}
			if got, want := payoutReorgCase(t, fixture.db, prepared.WithdrawalID),
				"resolved nonce_consumed_elsewhere by admin_user:owner@example.test frozen=0"; got != want {
				t.Fatalf("the reorg case is %q, want %q", got, want)
			}

			second := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
			node := evictionNode(signed)
			node.nonce, node.canonicalNonce = signed.Nonce()+1, signed.Nonce()+1
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
				cycle(t, worker, 1)
			})
			if got := payoutState(t, fixture, second); got != "broadcast/1/-/1/2" {
				t.Fatalf("the payout behind the failed one is %s, want sent", got)
			}
		})
	}
}

// Linked and still on chain, a payout is not waiting on its nonce, whatever the node says about it.
func TestTheConsumedNonceDoorLeavesALinkedPayoutNoReorgTook(t *testing.T) {
	t.Parallel()
	fixture, prepared, _ := evictedPayoutFixture(t)
	landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, prepared.TxHash, "detected")
	linkPayout(t, fixture)
	_, err := failConsumedPayoutAsRuntime(t, fixture.db, consumedPayoutRequest(t, fixture.db, prepared.WithdrawalID))
	var refusal *ops.ConsumedPayoutRefusal
	if !errors.As(err, &refusal) || refusal.Code != ops.ConsumedPayoutNotStuck {
		t.Fatalf("door on a linked payout = %v, want the %s refusal", err, ops.ConsumedPayoutNotStuck)
	}
}

// While its nonce is free the exact bytes can still land, so the operator's door leaves an EVM case to its lane.
func TestTheReorgCaseDoorLeavesAnEVMCaseWhoseNonceIsFree(t *testing.T) {
	t.Parallel()
	fixture, prepared, _ := evictedPayoutFixture(t)
	landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, prepared.TxHash, "detected")
	reorgOutDetectedPayout(t, fixture.db, fixture.blockchainID, prepared.TxHash)
	var caseID uuid.UUID
	if err := fixture.db.Raw(`SELECT id FROM outbound_canonical_reorg_cases WHERE withdrawal_id = ?`,
		prepared.WithdrawalID).Row().Scan(&caseID); err != nil {
		t.Fatal(err)
	}
	var err error
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		_, err = ops.SupersedeReorgCase(t.Context(), runtime, ops.SupersedeReorgCaseRequest{
			CaseID: caseID, Operator: "owner@example.test", Reason: "the node no longer has the transaction",
		})
	})
	testutil.RequireRefusal(t, err, "23514", "an EVM reorg case is superseded only once its nonce is proven taken",
		"end an EVM reorg case whose nonce is free")
	if got := payoutReorgCase(t, fixture.db, prepared.WithdrawalID); got != "open frozen=2" {
		t.Fatalf("a refused door left the case %q", got)
	}
}
