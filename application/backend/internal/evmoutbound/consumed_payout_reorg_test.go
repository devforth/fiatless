package evmoutbound

import (
	"bytes"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func linkPayout(t *testing.T, fixture preparationFixture) {
	t.Helper()
	if result, err := fixture.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement"); err != nil ||
		!result.Linked {
		t.Fatalf("link the detected payout: %+v %v", result, err)
	}
}

// Linked and still on chain, a payout is not waiting on its nonce, whatever the node says about it.
func TestTheConsumedNonceDoorLeavesALinkedPayoutNoReorgTook(t *testing.T) {
	t.Parallel()
	fixture, prepared, _ := evictedPayoutFixture(t)
	landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, prepared.TxHash, "detected")
	linkPayout(t, fixture)
	_, err := opstest.Fail(t, fixture.db, prepared.WithdrawalID)
	opstest.RequireRefusal(t, err, ops.PayoutSendMayLand, "a linked payout")
}

// A reorg took the payout's block and another transaction took its nonce: the door fails the payout on that proof, and
// the payout queued behind it is paid. Linked, the payout is confirming.
func TestTheConsumedNonceDoorFailsAPayoutAReorgTook(t *testing.T) {
	t.Parallel()
	for _, linked := range []bool{false, true} {
		t.Run(map[bool]string{false: "broadcast", true: "linked"}[linked], func(t *testing.T) {
			fixture, prepared, signed := evictedPayoutFixture(t)
			landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, prepared.TxHash, "detected")
			if linked {
				linkPayout(t, fixture)
			}
			reorgOutPayout(t, fixture.db, fixture.blockchainID, prepared.TxHash)
			confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
			reconcilePayouts(t, fixture, consumedNonceNode(signed), 2)
			sinkProofs(t, fixture.db, fixture.blockchainID)

			if _, err := opstest.Fail(t, fixture.db, prepared.WithdrawalID); err != nil {
				t.Fatalf("fail the payout whose nonce was taken: %v", err)
			}
			if state := loadFailedPayout(t, fixture.db, prepared.WithdrawalID); state.Withdrawal != "failed" ||
				state.ActiveHolds != 0 || state.FailedEvents != 1 {
				t.Fatalf("the failed payout is %+v, want failed with its holds released and announced once", state)
			}
			if listed := offChainByTheRunbook(t, fixture); len(listed) != 0 {
				t.Errorf("the runbook still lists %v, whose transaction can land no more", listed)
			}

			second := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
			sendQueued(t, fixture, signed.Nonce()+1)
			if got := payoutState(t, fixture, second); got != "broadcast/1/-/1/2" {
				t.Fatalf("the payout behind the failed one is %s, want sent", got)
			}
		})
	}
}

// One claim cycle over a treasury whose next free nonce is the given one.
func sendQueued(t *testing.T, fixture preparationFixture, nonce uint64) {
	t.Helper()
	node := &fakeOutboundNode{nonce: nonce, canonicalNonce: nonce, gasPrice: big.NewInt(1_000_000_000),
		header: &types.Header{Number: big.NewInt(1), BaseFee: big.NewInt(1)}}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		cycle(t, worker, 1)
	})
}

// The settled payout of an evicted fixture after a reorg took its block, with its landing for a second one.
func settledPayoutReorgedOut(
	t *testing.T, succeeded bool,
) (preparationFixture, PreparedSignedAttempt, *types.Transaction, canonicalSettlementFixture) {
	t.Helper()
	fixture, prepared, signed := evictedPayoutFixture(t)
	landing := canonicalSettlementFixture{
		broadcast:   broadcastFixture{db: fixture.db, store: fixture.store, prepared: prepared},
		transaction: settleLandedPayout(t, fixture, prepared, succeeded),
	}
	reverseCanonicalOutbound(t, landing, "reorg")
	return fixture, prepared, signed, landing
}

// A confirmed payout a reorg took is failed by the door once another transaction is proven to hold its nonce, and
// not one block earlier; its bytes are never sent again after it.
func TestTheDoorFailsAReorgedEVMPayoutOnlyOnItsNonceProof(t *testing.T) {
	t.Parallel()
	fixture, prepared, signed, _ := settledPayoutReorgedOut(t, true)
	db, withdrawalID := fixture.db, prepared.WithdrawalID
	// Both charges given back and the payout failed by hand, then rolled back: the schema asks for the same proof.
	byHand := func() (answer error) {
		testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			_ = runtime.Transaction(func(tx *gorm.DB) error {
				audit := uuid.New()
				testutil.MustExec(t, tx, `
					INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
					VALUES (?, 'system', 'by hand', 'withdrawal.failed', 'withdrawal', ?, '{}', now())`, audit,
					withdrawalID.String())
				testutil.MustExec(t, tx, `
					INSERT INTO ledger_postings (id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
					       source_type, audit_event_id, reverses_posting_id, created_by, effective_at, created_at)
					SELECT gen_random_uuid(), ledger_account_id, blockchain_id, chain_asset_id, 'credit', amount, 'reversal',
					       'reversal', ?, id, 'by hand', now(), now()
					  FROM ledger_postings WHERE withdrawal_id = ? AND source_type = 'withdrawal_settlement'`, audit,
					withdrawalID)
				answer = tx.Exec(`
					UPDATE withdrawals
					   SET status = 'failed', failure_code = 'failed_by_operator', failure_message = 'by hand',
					       completed_at = clock_timestamp(), updated_at = clock_timestamp()
					 WHERE id = ?`, withdrawalID).Error
				return errors.New("roll back")
			})
		})
		return answer
	}
	refused := func(when string) {
		t.Helper()
		testutil.RequireRefusal(t, byHand(), "55000", "terminal withdrawal is immutable", "fail it by hand "+when)
		_, err := opstest.Fail(t, db, withdrawalID)
		opstest.RequireRefusal(t, err, ops.PayoutSendMayLand, when)
		if got, want := reorgedBooks(t, db, withdrawalID),
			"confirmed/reverted settled=2 reversals=0 off_chain=true"; got != want {
			t.Fatalf("the refused door %s left the payout %s, want %s", when, got, want)
		}
	}
	refused("without a proof")
	confirmPayoutChain(t, db, fixture.blockchainID, 1, testReorgDepth)
	reconcilePayouts(t, fixture, consumedNonceNode(signed), 1)
	if proofs := loadPayoutProofs(t, db, prepared); len(proofs) != 1 {
		t.Fatalf("proofs %+v, want the taken nonce of the reorged payout proven once", proofs)
	}
	if flags := loadPayoutFlags(t, db, withdrawalID); len(flags) != 0 {
		t.Fatalf("a settled payout was flagged: %+v", flags)
	}
	refused("on a proof a followed reorg can still take")
	sinkProofs(t, db, fixture.blockchainID)
	if err := byHand(); err != nil {
		t.Fatalf("fail it by hand on the proof: %v", err)
	}

	failed, err := opstest.Fail(t, db, withdrawalID)
	if err != nil || failed.Status != "failed" {
		t.Fatalf("the door answered %+v, %v; want the payout failed as dead", failed, err)
	}
	if got, want := reorgedBooks(t, db, withdrawalID),
		"failed/reverted settled=2 reversals=2 off_chain=true"; got != want {
		t.Fatalf("the door left the payout %s, want %s", got, want)
	}
	_, err = opstest.Fail(t, db, withdrawalID)
	opstest.RequireRefusal(t, err, ops.PayoutEnded, "a second run")
	node := evictionNode(signed)
	node.header = underCap(signed)
	reconcilePayouts(t, fixture, node, 2)
	if len(node.sent) != 0 {
		t.Fatalf("a payout reported failed was sent again %d times", len(node.sent))
	}
}

// A sweep a reorg took holds its address while its bytes may land: until another transaction is proven to hold its nonce.
func TestAReorgedEVMSweepFreesItsAddressOnItsNonceProof(t *testing.T) {
	t.Parallel()
	fixture, prepared, signed, _ := settledPayoutReorgedOut(t, true)
	wallet := testutil.SeedDepositWallet(t, fixture.db, fixture.blockchainID, "reorged-sweep")
	// The fixture's payout, recast while the lane reads it.
	recast := func(set string) {
		testutil.WithTriggersDisabled(t, fixture.db, "withdrawals", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `UPDATE withdrawals SET `+set+` FROM deposit_wallets AS wallet
				WHERE wallet.id = ? AND withdrawals.id = ?`, wallet, prepared.WithdrawalID)
		})
	}
	recast(`kind = 'sweep', source_wallet_id = wallet.id, source_address = wallet.address, max_fee_atomic = 21000,
		external_id = NULL, new_destination = NULL`)
	defer recast(`kind = 'payout', source_wallet_id = NULL, source_address = NULL, max_fee_atomic = NULL,
		external_id = 'reorged-sweep', new_destination = false`)
	mayLand := func() (may bool) {
		t.Helper()
		if err := fixture.db.Raw(`SELECT `+outbound.MayLandAgain("moved")+` FROM withdrawals AS moved WHERE moved.id = ?`,
			prepared.WithdrawalID).Row().Scan(&may); err != nil {
			t.Fatal(err)
		}
		return may
	}
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
	reconcilePayouts(t, fixture, consumedNonceNode(signed), 1)
	if !mayLand() {
		t.Fatal("the address is free on a proof a followed reorg can still take")
	}
	sinkProofs(t, fixture.db, fixture.blockchainID)
	if mayLand() {
		t.Fatal("the address waits for a sweep whose nonce another transaction holds")
	}
}

// A payout the chain failed is never sent again, so a reorg of its block leaves its nonce empty below the next payout.
// The door fills that nonce, and the lane signs the fill only while the failed payout's bytes are still off chain.
func TestTheGapAReorgedFailedPayoutLeavesIsFilled(t *testing.T) {
	t.Parallel()
	seed := func(t *testing.T, succeeded bool) (
		preparationFixture, *types.Transaction, canonicalSettlementFixture, uuid.UUID) {
		t.Helper()
		fixture, prepared, signed := evictedPayoutFixture(t)
		landing := canonicalSettlementFixture{
			broadcast:   broadcastFixture{db: fixture.db, store: fixture.store, prepared: prepared},
			transaction: settleLandedPayout(t, fixture, prepared, succeeded),
		}
		if err := fixture.db.First(&landing.block, "blockchain_id = ? AND position = 1", fixture.blockchainID).Error; err != nil {
			t.Fatal(err)
		}
		next := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
		sendQueued(t, fixture, signed.Nonce()+1)
		if got := payoutState(t, fixture, next); got != "broadcast/1/-/1/2" {
			t.Fatalf("premise: the next payout is %s, want sent above the settled one", got)
		}
		reverseCanonicalOutbound(t, landing, "reorg")
		return fixture, signed, landing, next
	}
	atNonce := func(signed *types.Transaction) *fakeOutboundNode {
		node := evictionNode(signed)
		node.header = underCap(signed)
		return node
	}

	t.Run("filled", func(t *testing.T) {
		t.Parallel()
		fixture, signed, landing, next := seed(t, false)
		requireWaitingNonce(t, fixture.db, next, nil, "8 above 7")
		requested, err := opstest.FillNonceGap(t, fixture.db, next, signed.Nonce())
		if err != nil {
			t.Fatalf("the door refused the nonce of a failed payout a reorg took: %v", err)
		}
		node := atNonce(signed)
		reconcilePayouts(t, fixture, node, 1)
		if fill := loadGapFill(t, fixture.db, requested.ID); fill.Status != "signed" || fill.TxHash == nil ||
			*fill.TxHash == landing.transaction.TxHash {
			t.Fatalf("the fill is %+v, want signed", fill)
		}
		atGap := 0
		for _, wire := range node.sent {
			if bytes.Equal(wire, landing.broadcast.prepared.SignedTransactionBytes()) {
				t.Fatal("the failed payout's bytes were sent again")
			}
			if reconciliationTestTransaction(t, wire).Nonce() == signed.Nonce() {
				atGap++
			}
		}
		if atGap != 1 {
			t.Fatalf("sent %v, want one fill at the failed payout's nonce", sentNonces(t, node))
		}
	})

	// One reorg took both: the confirmed payout above is sent again every tick and waits on the empty nonce.
	t.Run("filled below a confirmed payout the same reorg took", func(t *testing.T) {
		t.Parallel()
		fixture, signed, landing, next := seed(t, false)
		_, err := opstest.FillNonceGap(t, fixture.db, landing.broadcast.prepared.WithdrawalID, signed.Nonce())
		opstest.RequireRefusal(t, err, ops.GapFillPayoutNotWaiting, "the fill")
		transactionID := uuid.New()
		testutil.WithTriggersDisabled(t, fixture.db, "chain_transactions", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `
				INSERT INTO chain_transactions
				SELECT (jsonb_populate_record(one, jsonb_build_object('id', ?::text, 'tx_hash', next.tx_hash,
				       'metadata', jsonb_build_object('nonce', ?::numeric)))).*
				  FROM chain_transactions AS one, withdrawals AS next WHERE one.id = ? AND next.id = ?`,
				transactionID, signed.Nonce()+1, landing.transaction.ID, next)
		})
		// Settled as its lane leaves it, but for its postings and events: put back before the fixture checks those.
		settled := func(set string) {
			testutil.WithTriggersDisabled(t, fixture.db, "withdrawals", func(tx *gorm.DB) {
				testutil.MustExec(t, tx, `UPDATE withdrawals SET `+set+` WHERE id = ?`, next)
			})
		}
		settled(`status = 'confirmed', completed_at = clock_timestamp(), updated_at = clock_timestamp(),
			chain_transaction_id = '` + transactionID.String() + `'`)
		defer settled(`status = 'broadcast', completed_at = NULL, chain_transaction_id = NULL`)
		testutil.WithTriggersDisabled(t, fixture.db, "evm_nonce_allocations", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `UPDATE evm_nonce_allocations SET status = 'confirmed' WHERE withdrawal_id = ?`, next)
		})
		requireWaitingNonce(t, fixture.db, next, nil, "8 above 7")
		requested, err := opstest.FillNonceGap(t, fixture.db, next, signed.Nonce())
		if err != nil {
			t.Fatalf("the door refused a confirmed payout that waits off chain on the empty nonce: %v", err)
		}
		reconcilePayouts(t, fixture, atNonce(signed), 1)
		if fill := loadGapFill(t, fixture.db, requested.ID); fill.Status != "signed" {
			t.Fatalf("the fill is %+v, want signed", fill)
		}
	})

	t.Run("not signed once the failed payout lands", func(t *testing.T) {
		t.Parallel()
		fixture, signed, landing, next := seed(t, false)
		requested, err := opstest.FillNonceGap(t, fixture.db, next, signed.Nonce())
		if err != nil {
			t.Fatal(err)
		}
		// It lands before the lane signs, and a node behind that block still shows its nonce empty.
		checkpointID := seedCanonicalReorgCheckpoint(t, landing)
		reincludeCanonicalOutbound(t, landing, checkpointID, landing.block.Position+1, "0x"+strings.Repeat("e", 64))
		node := atNonce(signed)
		asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
			testutil.RequireRefusal(t, worker.ReconcileNext(t.Context()), "23514",
				"a nonce gap fill takes only a nonce never signed by the gateway, below a waiting payout",
				"sign a fill at the nonce of a payout that landed again")
		})
		if fill := loadGapFill(t, fixture.db, requested.ID); fill.Status != "requested" || fill.TxHash != nil {
			t.Fatalf("the fill is %+v, want it unsigned", fill)
		}
		for _, nonce := range sentNonces(t, node) {
			if nonce == signed.Nonce() {
				t.Fatal("a fill was sent at the nonce of a payout that landed again")
			}
		}
	})

	t.Run("refused for a confirmed payout", func(t *testing.T) {
		t.Parallel()
		fixture, signed, _, next := seed(t, true)
		requireWaitingNonce(t, fixture.db, next, nil, "8 above none")
		_, err := opstest.FillNonceGap(t, fixture.db, next, signed.Nonce())
		opstest.RequireRefusal(t, err, ops.GapFillNonceSignedByUs, "the fill")
		auditID := uuid.New()
		testutil.MustExec(t, fixture.db, `
			INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
			VALUES (?, 'admin_user', 'owner@example.test', 'withdrawal.nonce_gap_fill_requested', 'withdrawal', ?,
			        clock_timestamp())`, auditID, next.String())
		testutil.RequireRefusal(t, fixture.db.Exec(`
			INSERT INTO evm_nonce_gap_fills (blockchain_id, address, nonce, withdrawal_id, requested_by, reason, audit_event_id)
			VALUES (?, ?, ?, ?, 'owner@example.test', 'probe', ?)`, fixture.blockchainID, fixture.signerAddress,
			signed.Nonce(), next, auditID).Error, "23514",
			"a nonce gap fill takes only a nonce never signed by the gateway, below a waiting payout",
			"fill the nonce of a confirmed payout that is still sent again")
	})
}
