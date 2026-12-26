package evmoutbound

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const retiredLog = "a lower EVM nonce answer at a newer confirmed block retired the answers kept above it"

// The kept answers retired, as position/account nonce.
func loadRetirements(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) string {
	t.Helper()
	var rows []string
	if err := db.Raw(`
		SELECT block_position || '/' || account_nonce FROM evm_nonce_consumption_proofs
		 WHERE blockchain_id = ? AND retired_at IS NOT NULL ORDER BY block_position, nonce`, blockchainID).
		Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return strings.Join(rows, ",")
}

// The canonical block at position, by id and lowercase hash.
func blockAt(t *testing.T, fixture preparationFixture, hashes map[int64]common.Hash, position int64) (uuid.UUID, string) {
	t.Helper()
	var id uuid.UUID
	if err := fixture.db.Raw(`SELECT id FROM chain_blocks WHERE blockchain_id = ? AND position = ?`,
		fixture.blockchainID, position).Row().Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id, strings.ToLower(hashes[position].Hex())
}

// A provider's answer at position that nonce is taken, kept as the lanes keep one; returns its row.
func keepAnswer(
	t *testing.T, fixture preparationFixture, hashes map[int64]common.Hash, nonce string, position int64, account uint64,
) uuid.UUID {
	t.Helper()
	id, hash := blockAt(t, fixture, hashes, position)
	if err := RecordNonceConsumption(fixture.db, ConsumedNonceCheck{
		BlockchainID: fixture.blockchainID, Address: fixture.signerAddress, Nonce: nonce, BlockID: id,
		BlockPosition: position, BlockHash: hash, ReorgDepth: testReorgDepth,
	}, account, preparationProviderID, "retirement-test"); err != nil {
		t.Fatal(err)
	}
	var proof uuid.UUID
	if err := fixture.db.Raw(`SELECT id FROM evm_nonce_consumption_proofs WHERE blockchain_id = ? AND nonce = ?::numeric
		AND block_id = ?`, fixture.blockchainID, nonce, id).Row().Scan(&proof); err != nil {
		t.Fatal(err)
	}
	return proof
}

func answerAt(answer *AccountNonceAt) string {
	if answer == nil {
		return "none"
	}
	return fmt.Sprintf("%d@%d", answer.Nonce, answer.BlockPosition)
}

// A kept answer one too high held every payout for good; a replaced provider's lower answer at a newer confirmed block
// retires it, on the cursor path and the adoption path alike.
func TestAWrongKeptAnswerStopsHoldingOnceAProviderAnswersLowerAtANewerBlock(t *testing.T) {
	for name, tc := range map[string]struct{ pending uint64 }{
		// The gateway signed nonce 0 and nothing else used the key: the count is 1.
		"cursor path": {pending: 1},
		// An outside transaction took nonce 1 as well: the count is 2.
		"adoption path": {pending: 2},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := seedPreparationFixture(t)
			seedNonceCursor(t, fixture, 1)
			confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip)
			withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
			fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
			logs := captureLaneLog(t)
			tick := func(node *fakeOutboundNode) {
				asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
					cycle(t, worker, 1)
				})
			}
			held := "queued/0/" + treasuryNonceDriftCode + "/0/0"

			faulty := &fakeOutboundNode{nonce: tc.pending, canonicalNonce: tc.pending + 1, gasPrice: big.NewInt(1_000_000_000)}
			tick(faulty)
			kept := fmt.Sprintf("%d/%d/%d", proofTip, tc.pending+1, testReorgDepth)
			if proofs := strings.Join(loadAddressProofs(t, fixture, 1), ","); proofs != kept {
				t.Fatalf("proofs for nonce 1 are %q, want the faulty answer %s kept", proofs, kept)
			}

			healthy := &fakeOutboundNode{nonce: tc.pending, canonicalNonce: tc.pending, gasPrice: big.NewInt(1_000_000_000)}
			tick(healthy)
			if state := payoutState(t, fixture, withdrawalID); state != held || len(faulty.sent)+len(healthy.sent) != 0 {
				t.Fatalf("the payout is %s, want it held while the confirmed block is the one the wrong answer was "+
					"read at", state)
			}
			retired := loadRetirements(t, fixture.db, fixture.blockchainID)
			if retired != "" || len(healthy.nonceReads) != 0 {
				t.Fatalf("retired %q reading %d blocks, want none at the block the kept answer was read at", retired,
					len(healthy.nonceReads))
			}

			confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip+1)
			tick(healthy)
			if nonces := sentNonces(t, healthy); len(nonces) != 1 || nonces[0] != tc.pending {
				t.Fatalf("sent at %v, want one payout at the true count %d", nonces, tc.pending)
			}
			want := fmt.Sprintf("%d/%d", proofTip, tc.pending+1)
			if retired := loadRetirements(t, fixture.db, fixture.blockchainID); retired != want {
				t.Fatalf("retired %q, want %q", retired, want)
			}
			if drifts := loadNonceDrifts(t, fixture.db, fixture.blockchainID); len(drifts) != 0 {
				t.Fatalf("drifts %+v, want none once the wrong answer is retired", drifts)
			}
			var proof uuid.UUID
			if err := fixture.db.Raw(`SELECT id FROM evm_nonce_consumption_proofs WHERE retired_at IS NOT NULL`).
				Row().Scan(&proof); err != nil {
				t.Fatal(err)
			}
			named := fmt.Sprintf("address=%s account_nonce=%d block_position=%d retired=1 provider=%s proof_ids=[%s]",
				fixture.signerAddress, tc.pending, proofTip+1, preparationProviderID, proof)
			if logged := logs.String(); !strings.Contains(logged, retiredLog) || !strings.Contains(logged, named) {
				t.Fatalf("logged %s; want the retirement named with %s", logged, named)
			}
		})
	}
}

// A wrong answer the database would not withdraw keeps holding the payouts, and the lane names why.
func TestAWithdrawalTheDatabaseRefusesIsReported(t *testing.T) {
	t.Parallel()
	g := newNonceGate(t, proofTip, 1, &fakeOutboundNode{nonce: 2, canonicalNonce: 3})
	g.tick(1)
	g.requireProofs(1, proofAt(proofTip, 3))
	g.confirm(proofTip + 1)
	g.node.canonicalNonce = 2
	testutil.MustExec(t, g.db, `REVOKE UPDATE (retired_at) ON evm_nonce_consumption_proofs FROM fiatless_runtime`)
	if failed := errors.Join(g.try(1)...); failed == nil ||
		!strings.Contains(failed.Error(), "retire the EVM nonce answers a newer one contradicts") {
		t.Fatalf("the tick answered %v, want the withdrawal's own error", failed)
	}
	g.requireHeld(2, 1)
}

// One cycle of each of the payout lane's tasks at reorgDepth, as the runtime role.
func laneCycle(t *testing.T, fixture preparationFixture, node NodeRPC, reorgDepth uint64) {
	t.Helper()
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		worker.retryDelay, worker.reorgDepth = time.Microsecond, reorgDepth
		if err := errors.Join(worker.ProcessNext(t.Context()), worker.ReconcileNext(t.Context()),
			worker.RecoverExpired(t.Context())); err != nil {
			t.Fatal(err)
		}
	})
}

func requireConsumedDoorRefuses(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) {
	t.Helper()
	failed, err := failConsumedPayoutAsRuntime(t, db, consumedPayoutRequest(t, db, withdrawalID))
	var refusal *ops.ConsumedPayoutRefusal
	if !errors.As(err, &refusal) || refusal.Code != ops.ConsumedNonceNotProven {
		t.Fatalf("the door answered %+v (%v) for a payout whose bytes can still land, want %s", failed, err,
			ops.ConsumedNonceNotProven)
	}
}

// A faulty node showed a signed payout's nonce taken and was replaced. With no other payout queued, the first newer
// confirmed block withdraws that answer, so neither door fails a payout whose bytes can still land.
func TestAWrongNonceProofIsWithdrawnAtTheNextConfirmedBlockWithNoPayoutQueued(t *testing.T) {
	t.Parallel()
	type signedPayout struct {
		fixture  preparationFixture
		prepared PreparedSignedAttempt
	}
	reorgedDoorRefuses := func(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) {
		if failed, err := failReorgedPayoutAsRuntime(t, db, withdrawalID); !errors.Is(err, ops.ErrReorgedPayoutMayLand) {
			t.Fatalf("the door answered %+v (%v), want it refused: the bytes can still land", failed, err)
		}
	}
	for name, tc := range map[string]struct {
		seed        func(*testing.T) signedPayout
		doorRefuses func(*testing.T, *gorm.DB, uuid.UUID)
	}{
		"in reconciliation": {doorRefuses: requireConsumedDoorRefuses, seed: func(t *testing.T) signedPayout {
			fixture := seedReconciliationFixture(t)
			return signedPayout{fixture.preparationFixture, fixture.prepared}
		}},
		"broadcast": {doorRefuses: requireConsumedDoorRefuses, seed: func(t *testing.T) signedPayout {
			fixture, prepared, _ := evictedPayoutFixture(t)
			return signedPayout{fixture, prepared}
		}},
		"linked, then taken by a reorg": {doorRefuses: requireConsumedDoorRefuses, seed: func(t *testing.T) signedPayout {
			fixture, prepared, _ := evictedPayoutFixture(t)
			landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, prepared.TxHash, "detected")
			linkPayout(t, fixture)
			reorgOutPayout(t, fixture.db, fixture.blockchainID, prepared.TxHash)
			return signedPayout{fixture, prepared}
		}},
		"settled, then taken by a reorg": {doorRefuses: reorgedDoorRefuses, seed: func(t *testing.T) signedPayout {
			fixture, prepared, _, _ := settledPayoutReorgedOut(t, true)
			return signedPayout{fixture, prepared}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			payout := tc.seed(t)
			fixture, signed := payout.fixture, reconciliationTestTransaction(t, payout.prepared.SignedTransactionBytes())
			confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
			// A broadcast payout is flagged on the first cycle and proven on the second.
			for range 2 {
				laneCycle(t, fixture, consumedNonceNode(signed), testReorgDepth)
			}
			if proofs := loadPayoutProofs(t, fixture.db, payout.prepared); len(proofs) != 1 || proofs[0].AccountNonce != 8 {
				t.Fatalf("proofs %+v, want the faulty node's 8 kept", proofs)
			}
			holds := loadPayoutLane(t, fixture.db, payout.prepared.WithdrawalID).ActiveHolds

			sinkProofs(t, fixture.db, fixture.blockchainID)
			laneCycle(t, fixture, evictionNode(signed), testReorgDepth)
			if retired := loadRetirements(t, fixture.db, fixture.blockchainID); retired != "1/8" {
				t.Fatalf("withdrew %q, want the faulty node's 1/8", retired)
			}
			tc.doorRefuses(t, fixture.db, payout.prepared.WithdrawalID)
			if after := loadPayoutLane(t, fixture.db, payout.prepared.WithdrawalID); after.Withdrawal == "failed" ||
				after.ActiveHolds != holds {
				t.Fatalf("the payout is %+v, want it live with its %d holds", after, holds)
			}
		})
	}
}

// The wrong answer is also the node's pending count, so the gate only waits for it to sink. The proof is withdrawn
// meanwhile, and the door called at the very block that would have sunk it refuses.
func TestAWrongNonceProofEqualToThePendingCountIsWithdrawnBeforeItSinks(t *testing.T) {
	t.Parallel()
	const depth = 5
	reconciled := seedReconciliationFixture(t)
	fixture, payout := reconciled.preparationFixture, reconciled.prepared.WithdrawalID
	signed := reconciliationTestTransaction(t, reconciled.prepared.SignedTransactionBytes())
	queued := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.0")
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 1)
	faulty := evictionNode(signed)
	faulty.nonce, faulty.canonicalNonce = 9, 9
	laneCycle(t, fixture, faulty, depth)
	// The gate kept it about the queued payout's nonce, the reconciliation about the signed one's.
	if proofs := loadPayoutProofs(t, fixture.db, reconciled.prepared); len(proofs) != 1 || proofs[0].AccountNonce != 9 {
		t.Fatalf("proofs %+v, want the faulty node's 9 kept", proofs)
	}

	healthy := evictionNode(signed)
	healthy.nonce = 9
	for tip := int64(2); tip <= depth; tip++ {
		confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, tip)
		laneCycle(t, fixture, healthy, depth)
	}
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, depth+1)
	requireConsumedDoorRefuses(t, fixture.db, payout)
	if retired := loadRetirements(t, fixture.db, fixture.blockchainID); retired != "1/9,1/9" {
		t.Fatalf("withdrew %q, want the faulty node's 9 about both nonces", retired)
	}
	if state := payoutState(t, fixture, queued); state != "queued/0/"+treasuryNonceDriftCode+"/0/0" {
		t.Fatalf("the queued payout is %s, want it held for the pending count", state)
	}
}

// A node that lets another replica send while it answers the nonce at a block.
type interleavedNode struct {
	*fakeOutboundNode
	meanwhile func()
}

func (n *interleavedNode) CallContext(ctx context.Context, result any, method string, args ...any) error {
	if run := n.meanwhile; run != nil {
		n.meanwhile = nil
		run()
	}
	return n.fakeOutboundNode.CallContext(ctx, result, method, args...)
}

// The gate keeps a wrong answer about the next nonce just as another replica signs a payout at it: broadcast and never
// flagged, that payout has a proof the door would take. It is read again like any other.
func TestAWrongProofTheGateKeptAboutASentPayoutIsWithdrawn(t *testing.T) {
	t.Parallel()
	g := newNonceGate(t, 1, 1, &fakeOutboundNode{nonce: 1, canonicalNonce: 1})
	faulty := &interleavedNode{fakeOutboundNode: &fakeOutboundNode{nonce: 1, canonicalNonce: 2,
		gasPrice: big.NewInt(1_000_000_000)}, meanwhile: func() { g.tick(1) }}
	asRuntime(t, g.preparationFixture, map[uuid.UUID]NodeRPC{g.blockchainID: faulty}, func(worker *Worker) {
		cycle(t, worker, 1)
	})
	g.requireProofs(1, proofAt(1, 2))
	if state := payoutState(t, g.preparationFixture, g.payout); !strings.HasPrefix(state, "broadcast/1/") {
		t.Fatalf("the payout is %s, want it sent by the other replica", state)
	}
	g.confirm(2)
	g.node.found, g.node.pending = reconciliationTestTransaction(t, g.node.sent[0]), true
	laneCycle(t, g.preparationFixture, g.node, testReorgDepth)
	requireConsumedDoorRefuses(t, g.db, g.payout)
}

// The treasury's first payout, at nonce 0: a count of 0 withdraws the wrong proof while nothing the treasury sent has
// landed. Once an outside transaction landed the proof is right, and a node without the block, answering 0, leaves it.
func TestAZeroCountWithdrawsAProofOnlyWhileNothingOfTheAddressLanded(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		landed bool
		want   string
	}{
		"nothing landed":                {want: "1/1"},
		"an outside transaction landed": {landed: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newNonceGate(t, 1, 0, &fakeOutboundNode{})
			g.tick(1)
			g.requireSent(0)
			if tc.landed {
				landOutsideTransaction(t, g.db, g.blockchainID, g.signerAddress, 1)
			}
			taken := &fakeOutboundNode{nonce: 1, canonicalNonce: 1, gasPrice: big.NewInt(1_000_000_000)}
			reconcilePayouts(t, g.preparationFixture, taken, 2)
			g.requireProofs(0, proofAt(1, 1))

			g.confirm(2)
			reconcilePayouts(t, g.preparationFixture, &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)}, 1)
			if retired := loadRetirements(t, g.db, g.blockchainID); retired != tc.want {
				t.Fatalf("a count of 0 withdrew %q, want %q", retired, tc.want)
			}
			if !tc.landed {
				requireConsumedDoorRefuses(t, g.db, g.payout)
			}
		})
	}
}

// A right proof outlives an equal and a higher count at newer blocks, which record nothing, one below a nonce the
// gateway's own landed payout took, whatever the treasury sent before the install, and a node that does not answer.
func TestARightNonceProofIsNotWithdrawn(t *testing.T) {
	t.Parallel()
	fixture, prepared, first := evictedPayoutFixture(t)
	settleLandedPayout(t, fixture, prepared, true)
	payout := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	sendQueued(t, fixture, first.Nonce()+1)
	node := &fakeOutboundNode{nonce: 9, canonicalNonce: 9, gasPrice: big.NewInt(1_000_000_000)}
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 1)
	reconcilePayouts(t, fixture, node, 2)
	proven := []string{proofAt(1, 9)}
	if proofs := loadAddressProofs(t, fixture, 8); !slices.Equal(proofs, proven) {
		t.Fatalf("proofs %v, want %v", proofs, proven)
	}
	tip := int64(1)
	for name, tc := range map[string]struct {
		answer  uint64
		nodeErr error
		wantErr string
	}{
		"the same count": {answer: 9},
		"a higher count": {answer: 12},
		"a count below the gateway's landed nonce": {answer: 5, wantErr: "below the 8 the gateway's own transactions"},
		"no answer": {nodeErr: errors.New("header not found"), wantErr: "EVM node request failed"},
	} {
		tip++
		confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, tip)
		node.canonicalNonce, node.nonceErr, node.nonceReads = tc.answer, tc.nodeErr, nil
		var err error
		asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
			err = worker.proveConsumedPayoutNonces(t.Context())
		})
		if (err == nil) != (tc.wantErr == "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("%s: the step answered %v, want %q", name, err, tc.wantErr)
		}
		proofs, retired := loadAddressProofs(t, fixture, 8), loadRetirements(t, fixture.db, fixture.blockchainID)
		if len(node.nonceReads) != 1 || !slices.Equal(proofs, proven) || retired != "" {
			t.Fatalf("%s: proofs %v, withdrawn %q after %d reads; want the one proof standing after one", name, proofs,
				retired, len(node.nonceReads))
		}
	}
	failed, err := failConsumedPayoutAsRuntime(t, fixture.db, consumedPayoutRequest(t, fixture.db, payout))
	if err != nil || failed.ProofBlockPosition != 1 || failed.AccountNonce != "9" {
		t.Fatalf("the door answered %+v (%v), want the payout failed on its proof", failed, err)
	}
}

// What the step asks of the database and the node: one statement and one read for a payout, proven or not, no read at
// the block its proof was read at, and two statements more to withdraw a proof.
func TestTheStatementsAndNodeCallsOfANonceProofStep(t *testing.T) {
	t.Parallel()
	reconciled := seedReconciliationFixture(t)
	fixture := reconciled.preparationFixture
	signed := reconciliationTestTransaction(t, reconciled.prepared.SignedTransactionBytes())
	step := func(name string, tip int64, answer uint64, statements, reads int) {
		t.Helper()
		confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, tip)
		node := evictionNode(signed)
		node.canonicalNonce = answer
		var ran *[]string
		asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
			worker.store.db, ran = testutil.CaptureSQL(worker.store.db)
			if err := worker.proveConsumedPayoutNonces(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
		if len(*ran) != statements || len(node.nonceReads) != reads {
			t.Fatalf("%s: %d statements and %d reads, want %d and %d:\n%s", name, len(*ran), len(node.nonceReads),
				statements, reads, strings.Join(*ran, "\n"))
		}
	}
	step("the nonce is free", 1, 7, 1, 1)
	// A proof that names no depth, which no door takes, is not one.
	id, hash := blockAt(t, fixture, confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 1), 0)
	if err := RecordNonceConsumption(fixture.db, ConsumedNonceCheck{BlockchainID: fixture.blockchainID,
		Address: fixture.signerAddress, Nonce: "7", BlockID: id, BlockHash: hash}, 8, preparationProviderID, "test"); err != nil {
		t.Fatal(err)
	}
	step("it is taken", 1, 8, 2, 1)
	step("proven at the confirmed block", 1, 8, 1, 0)
	step("still taken a block on", 2, 8, 1, 1)
	// The gate keeps answers too: a second proof, at the new confirmed block. The older one is still checked there.
	keepAnswer(t, fixture, confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 3), "7", 3, 8)
	step("contradicted", 3, 7, 3, 1)
	step("the other proof is at the confirmed block", 3, 7, 1, 0)
	step("contradicted a block on", 4, 7, 3, 1)
	step("withdrawn", 4, 7, 1, 1)
	testutil.MustExec(t, fixture.db, `UPDATE chain_sync_checkpoints SET scanner_stale = TRUE WHERE blockchain_id = ?`,
		fixture.blockchainID)
	node := evictionNode(signed)
	reconcilePayouts(t, fixture, node, 1)
	if len(node.nonceReads) != 0 {
		t.Fatalf("read the nonce %d times with no confirmed block", len(node.nonceReads))
	}
}

// The payouts come in random order, so each case runs over many blocks: a proof the database would not withdraw, and
// another network's failing node, leave an unproven payout its turn at every one of them.
func TestAProvenPayoutKeepsNoUnprovenOneFromItsTurn(t *testing.T) {
	t.Parallel()
	const rounds = 8
	t.Run("a withdrawal the database refuses", func(t *testing.T) {
		t.Parallel()
		// Nonce 7 is a settled payout's a reorg took, nonce 8 the next one's, wrongly proven taken.
		fixture, prepared, _ := evictedPayoutFixture(t)
		landing := canonicalSettlementFixture{
			broadcast:   broadcastFixture{db: fixture.db, store: fixture.store, prepared: prepared},
			transaction: settleLandedPayout(t, fixture, prepared, true),
		}
		createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
		sendQueued(t, fixture, 8)
		reverseCanonicalOutbound(t, landing, "reorg")
		keepAnswer(t, fixture, confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 2), "8", 2, 9)
		testutil.MustExec(t, fixture.db, `REVOKE UPDATE (retired_at) ON evm_nonce_consumption_proofs FROM fiatless_runtime`)
		node := &fakeOutboundNode{canonicalNonce: 8}
		for tip := int64(3); tip < 3+rounds; tip++ {
			confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, tip)
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
				testutil.RequireRefusal(t, worker.proveConsumedPayoutNonces(t.Context()), "42501",
					"permission denied for table evm_nonce_consumption_proofs", "withdraw a proof without the grant")
			})
			requireProvenThenForget(t, fixture, 7, tip)
			if reads := len(node.nonceReads); reads != 1 {
				t.Fatalf("block %d: %d reads of the treasury's nonce for its two payouts, want one", tip, reads)
			}
			node.nonceReads = nil
		}
		// Both proven, both contradicted: one withdrawal for the address.
		testutil.MustExec(t, fixture.db, `GRANT UPDATE (retired_at) ON evm_nonce_consumption_proofs TO fiatless_runtime`)
		tip := int64(3 + rounds)
		keepAnswer(t, fixture, confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, tip), "7", tip, 9)
		confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, tip+1)
		node.canonicalNonce = 7
		var ran *[]string
		asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
			worker.store.db, ran = testutil.CaptureSQL(worker.store.db)
			if err := worker.proveConsumedPayoutNonces(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
		var live int
		if err := fixture.db.Raw(`SELECT count(*) FROM evm_nonce_consumption_proofs WHERE blockchain_id = ?
			AND retired_at IS NULL`, fixture.blockchainID).Row().Scan(&live); err != nil {
			t.Fatal(err)
		}
		if len(*ran) != 3 || len(node.nonceReads) != 1 || live != 0 {
			t.Fatalf("%d statements and %d reads left %d proofs, want all withdrawn in 3 and 1:\n%s", len(*ran),
				len(node.nonceReads), live, strings.Join(*ran, "\n"))
		}
	})
	t.Run("more treasuries than a tick reads", func(t *testing.T) {
		t.Parallel()
		reconciled := seedReconciliationFixture(t)
		nodes, networks := map[uuid.UUID]NodeRPC{}, evictedPayoutBatch+2
		for i := range networks {
			f := seedPreparationNetwork(t, reconciled.db, strconv.Itoa(900000+i))
			createPreparationWithdrawal(t, f, f.nativeAssetID, "1.0")
			fundPreparationAccount(t, f, f.nativeAssetID, "5")
			sendQueued(t, f, 0)
			keepAnswer(t, f, confirmPayoutChain(t, f.db, f.blockchainID, 1, 2), "0", 1, 1)
			nodes[f.blockchainID] = &fakeOutboundNode{canonicalNonce: 1}
		}
		asRuntime(t, reconciled.preparationFixture, nodes, func(worker *Worker) {
			if err := worker.proveConsumedPayoutNonces(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
		reads := 0
		for _, node := range nodes {
			reads += len(node.(*fakeOutboundNode).nonceReads)
		}
		if reads != evictedPayoutBatch {
			t.Fatalf("%d reads for %d treasuries, want %d", reads, networks, evictedPayoutBatch)
		}
	})
	t.Run("another network's failing node", func(t *testing.T) {
		t.Parallel()
		reconciled := seedReconciliationFixture(t)
		down := reconciled.preparationFixture
		keepAnswer(t, down, confirmPayoutChain(t, down.db, down.blockchainID, 1, 2), "7", 1, 8)
		up := seedPreparationNetwork(t, down.db, "8454")
		confirmPayoutChain(t, up.db, up.blockchainID, 1, 1)
		createPreparationWithdrawal(t, up, up.nativeAssetID, "1.0")
		fundPreparationAccount(t, up, up.nativeAssetID, "5")
		sendQueued(t, up, 0)
		upNode := &fakeOutboundNode{nonce: 1, canonicalNonce: 1, gasPrice: big.NewInt(1_000_000_000)}
		// The first tick flags the payout, whose nonce another transaction took.
		reconcilePayouts(t, up, upNode, 1)
		nodes := map[uuid.UUID]NodeRPC{up.blockchainID: upNode,
			down.blockchainID: &fakeOutboundNode{nonceErr: errors.New("header not found")}}
		for tip := int64(2); tip < 2+rounds; tip++ {
			confirmPayoutChain(t, up.db, up.blockchainID, 1, tip)
			asRuntime(t, down, nodes, func(worker *Worker) {
				if err := worker.proveConsumedPayoutNonces(t.Context()); !errors.As(err, new(*nodeRequestError)) {
					t.Fatalf("the step answered %v, want the failing node named", err)
				}
			})
			requireProvenThenForget(t, up, 0, tip)
		}
	})
}

// Nonce is proven taken at position; that proof is then withdrawn, so the next block proves it anew.
func requireProvenThenForget(t *testing.T, fixture preparationFixture, nonce uint64, position int64) {
	t.Helper()
	forgotten := fixture.db.Exec(`UPDATE evm_nonce_consumption_proofs SET retired_at = clock_timestamp()
		WHERE blockchain_id = ? AND nonce = ? AND block_position = ? AND retired_at IS NULL`, fixture.blockchainID, nonce,
		position)
	if forgotten.Error != nil || forgotten.RowsAffected != 1 {
		t.Fatalf("block %d proved nonce %d %d times (%v), want once", position, nonce, forgotten.RowsAffected,
			forgotten.Error)
	}
}

// A retired answer counts nowhere a kept answer counts: the payout gate and preparation, the schema's release of a
// payout's or a top-up's allocation, the consumed-nonce candidates and door, and a gap fill's proof.
func TestARetiredAnswerIsEvidenceOfNothing(t *testing.T) {
	t.Parallel()
	reconciled := seedReconciliationFixture(t)
	fixture := reconciled.preparationFixture
	tip := int64(testReorgDepth + 2)
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, tip)
	if _, err := requestGapFill(t, fixture.db, reconciled.prepared.WithdrawalID, 6); err != nil {
		t.Fatal(err)
	}
	// A provider answered 9 at block 2: the gap fill's nonce 6 and the payout's 7 taken.
	keepAnswer(t, fixture, hashes, "6", 2, 9)
	keepAnswer(t, fixture, hashes, "7", 2, 9)
	networks := []uuid.UUID{fixture.blockchainID}
	view := func() string {
		t.Helper()
		kept, keptErr := KeptAnswerPast(fixture.db, fixture.blockchainID, fixture.signerAddress, 7)
		recorded, _, recordedErr := RecordedNonceProof(fixture.db, fixture.blockchainID, fixture.signerAddress, 9,
			testReorgDepth, math.MaxInt64)
		var payoutTaken bool
		takenErr := fixture.db.Raw(`SELECT evm_payout_nonce_consumed_elsewhere(?, ?, 7, ?)`, fixture.blockchainID,
			fixture.signerAddress, reconciled.prepared.TxHash).Row().Scan(&payoutTaken)
		candidates, candidatesErr := fixture.store.consumedPayoutCandidates(t.Context(), networks, testReorgDepth)
		proven := len(candidates) == 1 && candidates[0].Proven
		fills, fillsErr := fixture.store.openNonceGapFills(t.Context(), networks, testReorgDepth)
		if err := errors.Join(keptErr, recordedErr, takenErr, candidatesErr, fillsErr); err != nil || len(fills) != 1 {
			t.Fatalf("read the kept answers (%d fills): %v", len(fills), err)
		}
		return fmt.Sprintf("kept %s, recorded %s, taken %t, candidate proven %t, fill proven %t",
			answerAt(kept), answerAt(recorded), payoutTaken, proven, fills[0].Proven)
	}
	if got, want := view(), "kept 9@2, recorded 9@2, taken true, candidate proven true, fill proven true"; got != want {
		t.Fatalf("before any retirement: %s, want %s", got, want)
	}

	// The newest confirmed block reads 8: both answers were too high.
	id, hash := blockAt(t, fixture, hashes, tip)
	if err := RetireContradictedAnswers(fixture.db, fixture.blockchainID, fixture.signerAddress, AccountNonceAt{
		BlockID: id, BlockPosition: tip, BlockHash: hash, Nonce: 8,
	}, preparationProviderID); err != nil {
		t.Fatal(err)
	}
	if got, want := view(), "kept none, recorded none, taken false, candidate proven false, fill proven false"; got != want {
		t.Fatalf("after the retirement: %s, want %s", got, want)
	}

	// A true answer at block 1 shows nonce 7 taken: the door acts on it, never on the retired one at block 2.
	keepAnswer(t, fixture, hashes, "7", 1, 8)
	failed, err := failConsumedPayoutAsRuntime(t, fixture.db, consumedPayoutRequest(t, fixture.db,
		reconciled.prepared.WithdrawalID))
	if err != nil || failed.ProofBlockPosition != 1 || failed.AccountNonce != "8" {
		t.Fatalf("the door answered %+v (%v), want it to act on the answer 8 at block 1", failed, err)
	}
}

// Only a lower answer read at a newer canonical block the chain has confirmed retires a kept one, and only once. No
// other change of a proof passes, and the runtime may write no other column of it.
func TestOnlyALowerAnswerAtANewerConfirmedBlockRetiresAKeptOne(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	// A count of 2 through block 5: block 4 is confirmed, block 5 is not yet.
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 2, 5)
	// Another network with the same treasury and the same blocks.
	other := seedPreparationNetwork(t, fixture.db, "1")
	confirmPayoutChain(t, other.db, other.blockchainID, 2, 5)
	keepAnswer(t, fixture, hashes, "1", 2, 3)
	// Not above the newer answer, and at the newer block itself: both stand.
	keepAnswer(t, fixture, hashes, "0", 2, 1)
	keepAnswer(t, fixture, hashes, "2", 4, 5)
	at := func(network preparationFixture, position int64, nonce uint64) AccountNonceAt {
		id, hash := blockAt(t, network, hashes, position)
		return AccountNonceAt{BlockID: id, BlockPosition: position, BlockHash: hash, Nonce: nonce}
	}
	unknown, moved, forked := at(fixture, 4, 1), at(fixture, 4, 1), at(fixture, 4, 1)
	unknown.BlockID, moved.BlockPosition, forked.BlockHash = uuid.New(), 3, strings.ToLower(hashes[3].Hex())

	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		retires := func(name string, network uuid.UUID, address string, answer AccountNonceAt, want string) {
			t.Helper()
			if err := RetireContradictedAnswers(runtime, network, address, answer, preparationProviderID); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if retired := loadRetirements(t, fixture.db, fixture.blockchainID); retired != want {
				t.Fatalf("%s: retired %q, want %q", name, retired, want)
			}
		}
		treasury := fixture.signerAddress
		retires("an answer not lower", fixture.blockchainID, treasury, at(fixture, 4, 3), "")
		retires("at the kept answer's own block", fixture.blockchainID, treasury, at(fixture, 2, 1), "")
		retires("at a block not yet confirmed", fixture.blockchainID, treasury, at(fixture, 5, 1), "")
		retires("at another network's block", fixture.blockchainID, treasury, at(other, 4, 1), "")
		retires("of another network", other.blockchainID, treasury, at(fixture, 4, 1), "")
		retires("of another address", fixture.blockchainID, storeDestination, at(fixture, 4, 1), "")
		retires("at a block nobody stored", fixture.blockchainID, treasury, unknown, "")
		retires("at a position the block does not have", fixture.blockchainID, treasury, moved, "")
		retires("at a hash the block does not have", fixture.blockchainID, treasury, forked, "")
		retires("a lower answer at a newer confirmed block", fixture.blockchainID, treasury, at(fixture, 4, 1), "2/3")

		const times = `SELECT string_agg(retired_at::text, ',') FROM evm_nonce_consumption_proofs`
		var first, second string
		if err := fixture.db.Raw(times).Row().Scan(&first); err != nil {
			t.Fatal(err)
		}
		retires("the same answer again", fixture.blockchainID, treasury, at(fixture, 4, 1), "2/3")
		if err := fixture.db.Raw(times).Row().Scan(&second); err != nil || first != second {
			t.Fatalf("retired at %s, then at %s (%v): want the first time kept", first, second, err)
		}

		// Off the canonical chain a block neither retires an answer nor has one retired.
		orphan := func(position int64) {
			testutil.MustExec(t, fixture.db, `UPDATE chain_blocks SET status = 'orphaned'
				WHERE blockchain_id = ? AND position = ?`, fixture.blockchainID, position)
		}
		keepAnswer(t, fixture, hashes, "3", 1, 4)
		orphan(3)
		retires("at an orphaned block", fixture.blockchainID, treasury, at(fixture, 3, 1), "2/3")
		keepAnswer(t, fixture, hashes, "4", 2, 5)
		orphan(2)
		retires("with one answer at an orphaned block", fixture.blockchainID, treasury, at(fixture, 4, 1), "1/4,2/3")

		var writable string
		if err := runtime.Raw(`
			SELECT string_agg(attname, ',') FROM pg_attribute
			 WHERE attrelid = 'evm_nonce_consumption_proofs'::regclass AND attnum > 0 AND NOT attisdropped
			   AND has_column_privilege(attrelid, attnum, 'UPDATE')`).Row().Scan(&writable); err != nil ||
			writable != "retired_at" {
			t.Errorf("the runtime may update %q of a proof (%v), want retired_at alone", writable, err)
		}
		for _, statement := range []string{
			`UPDATE evm_nonce_consumption_proofs SET nonce = 0`, `DELETE FROM evm_nonce_consumption_proofs`,
		} {
			testutil.RequireRefusal(t, runtime.Exec(statement).Error, "42501", "permission denied", statement)
		}
	})
	for _, statement := range []string{
		`UPDATE evm_nonce_consumption_proofs SET retired_at = NULL WHERE retired_at IS NULL`,
		`UPDATE evm_nonce_consumption_proofs SET retired_at = NULL WHERE retired_at IS NOT NULL`,
		`UPDATE evm_nonce_consumption_proofs SET retired_at = now() WHERE retired_at IS NOT NULL`,
		`UPDATE evm_nonce_consumption_proofs SET retired_at = now(), account_nonce = 9 WHERE retired_at IS NULL`,
		`UPDATE evm_nonce_consumption_proofs SET provider = 'edited'`,
		`DELETE FROM evm_nonce_consumption_proofs`,
	} {
		testutil.RequireRefusal(t, fixture.db.Exec(statement).Error, "55000",
			"a nonce consumption proof is evidence: it is retired once and never changes", statement)
	}
}

// A transaction the gateway did not sign, from sender, as the scanner stores it at position.
func landOutsideTransaction(t *testing.T, db *gorm.DB, network uuid.UUID, sender string, position int64) {
	t.Helper()
	testutil.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
			effective_policy_id, effective_policy_version, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, required_position,
			confirmation_calculated_at, scanner_stale, sender_address, created_at, updated_at)
		SELECT gen_random_uuid(), block.blockchain_id, '0x' || encode(sha256(random()::text::bytea), 'hex'), block.id,
		       block.position, block.block_hash, 'detected', head.policy_id, head.policy_version, policy.required_confirmation_count, 0,
		       policy.required_confirmation_count, 0,
		       block.position + policy.required_confirmation_count - 1, now(), false, ?, now(), now()
		  FROM chain_blocks AS block
		  JOIN confirmation_policy_heads AS head ON head.blockchain_id = block.blockchain_id
		  JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE block.blockchain_id = ? AND block.position = ?`,
		strings.ToLower(sender), network, position)
}

// Each transaction the treasury sent that landed by the newer block took a nonce, so an answer below their count retires
// nothing: a node answering 0 for a block it does not hold cannot retire the true answer an outside send left.
func TestAnAnswerBelowTheTreasurysLandedSendsRetiresNothing(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 2, 5)
	other := seedPreparationNetwork(t, fixture.db, "1")
	confirmPayoutChain(t, other.db, other.blockchainID, 2, 5)
	// One outside transaction from the treasury landed by block 4, at block 1. The rest took no nonce by then: of
	// another address, on another network, in a later block and in an orphaned one.
	for _, sent := range []struct {
		network  uuid.UUID
		sender   string
		position int64
	}{
		{fixture.blockchainID, fixture.signerAddress, 1},
		{fixture.blockchainID, storeDestination, 1},
		{other.blockchainID, fixture.signerAddress, 1},
		{fixture.blockchainID, fixture.signerAddress, 5},
		{fixture.blockchainID, fixture.signerAddress, 2},
	} {
		landOutsideTransaction(t, fixture.db, sent.network, sent.sender, sent.position)
	}
	testutil.MustExec(t, fixture.db, `UPDATE chain_blocks SET status = 'orphaned' WHERE blockchain_id = ? AND position = 2`,
		fixture.blockchainID)
	keepAnswer(t, fixture, hashes, "0", 1, 1)
	// A provider answered 3 at block 3 for a true 1.
	keepAnswer(t, fixture, hashes, "1", 3, 3)
	retire := func(answer uint64) string {
		t.Helper()
		id, hash := blockAt(t, fixture, hashes, 4)
		if err := RetireContradictedAnswers(fixture.db, fixture.blockchainID, fixture.signerAddress, AccountNonceAt{
			BlockID: id, BlockPosition: 4, BlockHash: hash, Nonce: answer,
		}, preparationProviderID); err != nil {
			t.Fatal(err)
		}
		return loadRetirements(t, fixture.db, fixture.blockchainID)
	}
	if retired := retire(0); retired != "" {
		t.Fatalf("a 0 below the treasury's landed send retired %q", retired)
	}
	if retired := retire(1); retired != "3/3" {
		t.Fatalf("retired %q, want only the wrong answer 3 at block 3", retired)
	}
}

// A send the node refuses as nonce too low is warned once per address until one of its sends is accepted; nothing the
// node said is logged, since a provider's text can carry its URL.
func TestANonceTooLowRefusalIsWarnedOncePerEpisode(t *testing.T) {
	logs := captureLaneLog(t)
	warned := func() int {
		return strings.Count(logs.String(), "the node refused an EVM transaction as nonce too low")
	}
	signed := func(key *ecdsa.PrivateKey, nonce uint64) []byte {
		t.Helper()
		transaction, err := types.SignTx(types.NewTx(&types.LegacyTx{Nonce: nonce, GasPrice: big.NewInt(1), Gas: 21_000,
			To: &common.Address{}}), types.LatestSignerForChainID(big.NewInt(8453)), key)
		if err != nil {
			t.Fatal(err)
		}
		wire, err := transaction.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		return wire
	}
	treasury, err := crypto.HexToECDSA(strings.Repeat("2", 64))
	if err != nil {
		t.Fatal(err)
	}
	other, err := crypto.HexToECDSA(strings.Repeat("3", 64))
	if err != nil {
		t.Fatal(err)
	}
	network := uuid.New()
	var episodes NonceTooLowEpisodes
	episodes.Observe(network, signed(treasury, 2), errors.New("nonce too low: address 0xabc, tx: 2 state: 3"))
	episodes.Observe(network, signed(treasury, 2), errors.New("Nonce too low"))
	episodes.Observe(network, signed(treasury, 3), errors.New("insufficient funds for gas * price + value"))
	if warned() != 1 {
		t.Fatalf("warned %d times for one episode, want once:\n%s", warned(), logs.String())
	}
	episodes.Observe(network, signed(other, 0), errors.New("NONCE_TOO_LOW"))
	episodes.Observe(uuid.New(), signed(treasury, 2), errors.New("OldNonce, Current nonce: 3, nonce of rejected tx: 2"))
	if warned() != 3 {
		t.Fatalf("warned %d times, want once more for each other address and network", warned())
	}
	episodes.Observe(network, signed(treasury, 3), nil)
	episodes.Observe(network, signed(treasury, 3), errors.New("nonce too low"))
	if warned() != 4 || !strings.Contains(logs.String(), "the node accepts EVM transactions from the address again") {
		t.Fatalf("warned %d times; want an accepted send to end the episode and the next refusal warned:\n%s",
			warned(), logs.String())
	}
	if strings.Contains(logs.String(), "state: 3") {
		t.Fatalf("the node's own text was logged:\n%s", logs.String())
	}

	// Every payout send goes through it.
	fixture := seedPreparationFixture(t)
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip)
	createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), sendErr: errors.New("nonce too low")}
	before := warned()
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		cycle(t, worker, 1)
	})
	named := fmt.Sprintf("address=%s nonce=0", fixture.signerAddress)
	if len(node.sent) != 1 || warned() != before+1 || !strings.Contains(logs.String(), named) {
		t.Fatalf("sent %d, warned %d times; want the refused payout warned once with %s", len(node.sent),
			warned()-before, named)
	}
}
