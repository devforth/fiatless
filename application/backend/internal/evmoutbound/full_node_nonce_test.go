package evmoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A geth-family full node keeps account state for its newest blocks only; BNB Chain's dataseed nodes answer "missing
// trie node" from 127 blocks deep (evidence/round14/check/probes/state-depth-probe-2.log). This one keeps it at its
// head alone: the confirmed block with a count of one, never the block below the followed reorg depth.
type fullStateNode struct {
	*fakeOutboundNode
	positions map[common.Hash]int64
	head      int64
	// Reads refused for want of state.
	missing int
}

func onFullNode(node *fakeOutboundNode, hashes map[int64]common.Hash) *fullStateNode {
	full := &fullStateNode{fakeOutboundNode: node, positions: map[common.Hash]int64{}}
	full.grow(hashes)
	return full
}

// The node's chain moves with the scanner's: its head is the newest block named.
func (n *fullStateNode) grow(hashes map[int64]common.Hash) {
	for position, hash := range hashes {
		n.positions[hash] = position
		n.head = max(n.head, position)
	}
}

func (n *fullStateNode) CallContext(ctx context.Context, result any, method string, args ...any) error {
	if len(args) == 2 {
		if selector, ok := args[1].(gethrpc.BlockNumberOrHash); ok && selector.BlockHash != nil {
			if position, known := n.positions[*selector.BlockHash]; known && position < n.head {
				n.missing++
				return errors.New("missing trie node")
			}
		}
	}
	return n.fakeOutboundNode.CallContext(ctx, result, method, args...)
}

// The treasury's account nonce at each block named, with one outside transaction at nonce 0 mined at block mined.
func minedOutsideAt(node *fakeOutboundNode, hashes map[int64]common.Hash, mined int64) {
	if node.noncesAt == nil {
		node.noncesAt = map[common.Hash]uint64{}
	}
	for position, hash := range hashes {
		node.noncesAt[hash] = 0
		if position >= mined {
			node.noncesAt[hash] = 1
		}
	}
}

// The scanner rewinds to fork and runs on through tip on another branch, orphaning every canonical block from fork up;
// with nothing at fork it only extends the branch.
func rewindPayoutChain(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, fork, tip int64) map[int64]common.Hash {
	t.Helper()
	testutil.MustExec(t, db, `UPDATE chain_blocks SET status = 'orphaned'
		WHERE blockchain_id = ? AND position >= ? AND status = 'canonical'`, blockchainID, fork)
	var parent string
	if err := db.Raw(`SELECT block_hash FROM chain_blocks WHERE blockchain_id = ? AND position = ? AND status = 'canonical'`,
		blockchainID, fork-1).Scan(&parent).Error; err != nil || parent == "" {
		t.Fatalf("read the block below the fork: %q, %v", parent, err)
	}
	hashes := map[int64]common.Hash{}
	var last uuid.UUID
	for position := fork; position <= tip; position++ {
		hashes[position] = common.HexToHash(fmt.Sprintf("0x%064x", 0xfeed0000+position))
		last = uuid.New()
		testutil.MustExec(t, db, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, status, block_time)
			VALUES (?, ?, ?, ?, ?, 'canonical', now())`, last, blockchainID, position,
			strings.ToLower(hashes[position].Hex()), parent)
		parent = strings.ToLower(hashes[position].Hex())
	}
	testutil.MustExec(t, db, `
		UPDATE chain_sync_checkpoints
		   SET next_position = ?, last_block_id = ?, last_block_hash = ?, updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND stream = 'live:evm:canonical:v1'`, tip+1, last, parent, blockchainID)
	return hashes
}

// Held unclaimed by the drift row TreasuryNonceDrift's series reads while it is fresh, with no attempt spent, and
// named so in the public API.
func requireHeldByDrift(t *testing.T, fixture preparationFixture, withdrawalID uuid.UUID, node *fakeOutboundNode) {
	t.Helper()
	if state := payoutState(t, fixture, withdrawalID); state != "queued/0/"+treasuryNonceDriftCode+"/0/0" ||
		len(node.sent) != 0 {
		t.Fatalf("the payout is %s after %d sends, want it waiting unclaimed under %s", state, len(node.sent),
			treasuryNonceDriftCode)
	}
	if reason := apiWaitingReason(t, fixture.db, fixture.blockchainID, withdrawalID); reason != treasuryNonceDriftCode {
		t.Fatalf("the API says the payout waits for %q, want %s", reason, treasuryNonceDriftCode)
	}
	var fresh int64
	if err := fixture.db.Raw(`SELECT count(*) FROM evm_treasury_nonce_drifts
		WHERE blockchain_id = ? AND pending_nonce = 1 AND next_nonce = 0
		  AND observed_at > clock_timestamp() - interval '15 minutes'`, fixture.blockchainID).
		Scan(&fresh).Error; err != nil {
		t.Fatal(err)
	}
	if fresh != 1 {
		t.Fatalf("%d fresh drift rows name pending 1 over next 0, so TreasuryNonceDrift never fires", fresh)
	}
}

func requireSentAtOne(t *testing.T, fixture preparationFixture, withdrawalID uuid.UUID, node *fakeOutboundNode) {
	t.Helper()
	if nonces := sentNonces(t, node); len(nonces) != 1 || nonces[0] != 1 {
		t.Fatalf("sent at %v, want one payout at nonce 1", nonces)
	}
	if state := payoutState(t, fixture, withdrawalID); !strings.HasPrefix(state, "broadcast/1/") {
		t.Fatalf("the payout is %s, want broadcast on its first attempt", state)
	}
	if drifts := loadNonceDrifts(t, fixture.db, fixture.blockchainID); len(drifts) != 0 {
		t.Fatalf("the drift outlived its nonce: %+v", drifts)
	}
}

// (a) MC-1 on a full node: an outside treasury transaction is mined at nonce 0 before the network's first payout. The
// payouts wait unclaimed and named, spending no attempt, while the answer read at the confirmed block sinks below the
// followed reorg depth, and go out at nonce 1 once it has; a node that cannot answer at the confirmed block holds the
// network named too. The node is asked below the state it keeps on every tick the payouts wait.
func TestAMinedOutsideNonceOnAFullNodeWaitsNamedThenPaysOnceItsProofSinks(t *testing.T) {
	t.Parallel()
	for name, unreadable := range map[string]bool{
		"the node answers at the confirmed block":           false,
		"the node cannot answer at the confirmed block yet": true,
	} {
		t.Run(name, func(t *testing.T) {
			fixture := seedPreparationFixture(t)
			hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 2)
			withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
			fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
			outside := &fakeOutboundNode{nonce: 1, gasPrice: big.NewInt(1_000_000_000)}
			minedOutsideAt(outside, hashes, 2)
			node := onFullNode(outside, hashes)
			if unreadable {
				outside.nonceErr = errors.New("header not found")
			}
			failed := 0
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
				for range 5 {
					if err := worker.ProcessNext(t.Context()); err != nil {
						failed++
					}
				}
			})
			if want := map[bool]int{false: 0, true: 5}[unreadable]; failed != want {
				t.Fatalf("%d of 5 ticks failed, want %d", failed, want)
			}
			requireHeldByDrift(t, fixture, withdrawalID, outside)
			if unreadable {
				if proofs := loadAddressProofs(t, fixture, 0); len(proofs) != 0 {
					t.Fatalf("proven with no answer: %v", proofs)
				}
				outside.nonceErr = nil
				asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
					cycle(t, worker, 2)
				})
				requireHeldByDrift(t, fixture, withdrawalID, outside)
			}
			// Kept once, at the confirmed block; R8: it adopts nothing while a followed reorg can take that block.
			if proofs := loadAddressProofs(t, fixture, 0); strings.Join(proofs, ",") != "2/1/1" {
				t.Fatalf("proofs for nonce 0 %v, want the answer at the confirmed block 2", proofs)
			}

			hashes = confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 3)
			minedOutsideAt(outside, hashes, 2)
			node.grow(hashes)
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
				cycle(t, worker, 1)
			})
			requireSentAtOne(t, fixture, withdrawalID, outside)
			if want := map[bool]int{false: 5, true: 7}[unreadable]; node.missing != want {
				t.Fatalf("the node was asked %d times below the state it keeps, want %d: once per tick that waited",
					node.missing, want)
			}
			// Only reads at its head reach the node it wraps: the confirmed block, read until an answer is kept and
			// once more to adopt it.
			if want := map[bool]int{false: 2, true: 7}[unreadable]; len(outside.nonceReads) != want {
				t.Fatalf("the confirmed block was read %d times, want %d: a kept answer is not read again before "+
					"it sinks", len(outside.nonceReads), want)
			}
		})
	}
}

// The round 14 check's attack (evidence/round14/check/attacks/evmnonce-fullnode-1.log): an outside treasury transaction
// MINED at nonce 0 (pending and latest both 1, cursor 0) on a node without state at the proof block held the payout
// for good, with no drift row, failing every tick. Now the network waits named, and pays once the chain moves on.
func TestAMinedOutsideNonceOnAFullNodeIsAdopted(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	node := &prunedStateNode{
		fakeOutboundNode: &fakeOutboundNode{nonce: 1, canonicalNonce: 1, gasPrice: big.NewInt(1_000_000_000)},
		pruned:           map[common.Hash]bool{hashes[proofPosition]: true},
	}
	var failures []error
	tick := func(ticks int) {
		asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
			for range ticks {
				if err := worker.ProcessNext(t.Context()); err != nil {
					failures = append(failures, err)
				}
			}
		})
	}
	tick(20)
	requireHeldByDrift(t, fixture, withdrawalID, node.fakeOutboundNode)
	// The chain moves on, and the node drops the state of the block the answer was read at.
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip+1)
	node.pruned[hashes[proofTip]] = true
	tick(1)
	requireSentAtOne(t, fixture, withdrawalID, node.fakeOutboundNode)
	// Every waiting tick asks below the depth first; the first also keeps the answer at the confirmed block.
	if len(failures) != 0 || node.asked != 20 {
		t.Fatalf("%d ticks failed (%v) and %d reads met a block without state, want none and 20", len(failures),
			errors.Join(failures...), node.asked)
	}
}

// The round 14 check's node: state everywhere but at the blocks pruned.
type prunedStateNode struct {
	*fakeOutboundNode
	pruned map[common.Hash]bool
	asked  int
}

func (n *prunedStateNode) CallContext(ctx context.Context, result any, method string, args ...any) error {
	if len(args) == 2 {
		if selector, ok := args[1].(gethrpc.BlockNumberOrHash); ok && selector.BlockHash != nil &&
			n.pruned[*selector.BlockHash] {
			n.asked++
			return errors.New("missing trie node")
		}
	}
	return n.fakeOutboundNode.CallContext(ctx, result, method, args...)
}

// A node that holds a read of old state until the caller gives up, as one slow to refuse it can.
type hangingStateNode struct {
	*fakeOutboundNode
	hang common.Hash
}

func (n *hangingStateNode) CallContext(ctx context.Context, result any, method string, args ...any) error {
	// As a real client: a call made after its deadline fails.
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(args) == 2 {
		if selector, ok := args[1].(gethrpc.BlockNumberOrHash); ok && selector.BlockHash != nil &&
			*selector.BlockHash == n.hang {
			<-ctx.Done()
			return ctx.Err()
		}
	}
	return n.fakeOutboundNode.CallContext(ctx, result, method, args...)
}

// A node that never answers below the followed reorg depth still answers at the confirmed block on the same tick, so
// the network waits named on an answer that sinks instead of failing every tick.
func TestANodeThatHangsBelowTheReorgDepthStillAnswersAtTheConfirmedBlock(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	node := &hangingStateNode{
		fakeOutboundNode: &fakeOutboundNode{nonce: 1, canonicalNonce: 1, gasPrice: big.NewInt(1_000_000_000)},
		hang:             hashes[proofPosition],
	}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		worker.observationTimeout = 2 * time.Second
		cycle(t, worker, 1)
	})
	requireHeldByDrift(t, fixture, withdrawalID, node.fakeOutboundNode)
	want := fmt.Sprintf("%d/1/%d", proofTip, testReorgDepth)
	if proofs := loadAddressProofs(t, fixture, 0); strings.Join(proofs, ",") != want {
		t.Fatalf("proofs for nonce 0 %v, want %s: the answer at the confirmed block", proofs, want)
	}
}

// An adoption whose read at the confirmed block the node refuses, or holds until the caller gives up: the network
// waits named, sending nothing and spending no attempt, and pays once the node answers there.
func TestAnAdoptionTheConfirmedBlockDoesNotAnswerForSendsNothing(t *testing.T) {
	t.Parallel()
	for name, unanswered := range map[string]func(*fakeOutboundNode, common.Hash) NodeRPC{
		"the node refuses the read": func(node *fakeOutboundNode, confirmed common.Hash) NodeRPC {
			return &prunedStateNode{fakeOutboundNode: node, pruned: map[common.Hash]bool{confirmed: true}}
		},
		"the node holds the read": func(node *fakeOutboundNode, confirmed common.Hash) NodeRPC {
			return &hangingStateNode{fakeOutboundNode: node, hang: confirmed}
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := seedPreparationFixture(t)
			hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip)
			withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
			fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
			// An archive node: its answer below the reorg depth equals the pending count.
			archive := &fakeOutboundNode{nonce: 1, canonicalNonce: 1, gasPrice: big.NewInt(1_000_000_000)}
			var err error
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: unanswered(archive, hashes[proofTip])},
				func(worker *Worker) {
					worker.observationTimeout = 2 * time.Second
					err = worker.ProcessNext(t.Context())
				})
			if err == nil || !strings.Contains(err.Error(), "read the EVM treasury nonce at the confirmed block") {
				t.Fatalf("the tick answered %v, want the unanswered read at the confirmed block named", err)
			}
			requireHeldByDrift(t, fixture, withdrawalID, archive)
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: archive}, func(worker *Worker) {
				cycle(t, worker, 1)
			})
			requireSentAtOne(t, fixture, withdrawalID, archive)
		})
	}
}

// One slow answer below the reorg depth costs a tick, not the wait for the answer kept at the confirmed block to sink.
func TestAnAnswerBelowTheReorgDepthAfterASlowOneIsAdoptedOnTheNextTick(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	node := &hangingStateNode{
		fakeOutboundNode: &fakeOutboundNode{nonce: 1, canonicalNonce: 1, gasPrice: big.NewInt(1_000_000_000)},
		hang:             hashes[proofPosition],
	}
	tick := func() {
		asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
			worker.observationTimeout = 2 * time.Second
			cycle(t, worker, 1)
		})
	}
	tick()
	requireHeldByDrift(t, fixture, withdrawalID, node.fakeOutboundNode)
	node.hang = common.Hash{}
	tick()
	requireSentAtOne(t, fixture, withdrawalID, node.fakeOutboundNode)
	want := fmt.Sprintf("%d/1/%d,%d/1/%d", proofPosition, testReorgDepth, proofTip, testReorgDepth)
	if proofs := loadAddressProofs(t, fixture, 0); strings.Join(proofs, ",") != want {
		t.Fatalf("proofs for nonce 0 %v, want %s: adopted below the depth, beside the answer kept unsunk", proofs, want)
	}
}

// A stale pending answer at an older kept answer's nonce still waits: a newer kept answer shows that nonce taken.
func TestAStalePendingAnswerAtAnOlderProofsNonceStillWaits(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 2)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	// Outside transactions at nonce 0 in block 2 and at nonce 1 in block 3.
	outside := &fakeOutboundNode{nonce: 1, gasPrice: big.NewInt(1_000_000_000),
		noncesAt: map[common.Hash]uint64{hashes[2]: 1}}
	node := onFullNode(outside, hashes)
	tick := func() {
		asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
			cycle(t, worker, 1)
		})
	}
	tick()
	hashes = confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 3)
	outside.noncesAt[hashes[3]], outside.nonce = 2, 2
	node.grow(hashes)
	tick()
	if kept := strings.Join(append(loadAddressProofs(t, fixture, 0), loadAddressProofs(t, fixture, 1)...), ","); kept !=
		"2/1/1,3/2/1" {
		t.Fatalf("kept %s, want nonce 0 taken at block 2 and nonce 1 at block 3", kept)
	}
	// Both answers sink, and the pending answer goes stale at the older one's nonce.
	hashes = confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 4)
	outside.noncesAt[hashes[4]], outside.nonce = 2, 1
	node.grow(hashes)
	tick()
	requireHeldByDrift(t, fixture, withdrawalID, outside)
	outside.nonce = 2
	tick()
	if nonces := sentNonces(t, outside); len(nonces) != 1 || nonces[0] != 2 {
		t.Fatalf("sent at %v, want one payout at the fresh nonce 2", nonces)
	}
}

// An answer kept at a stale pending count sinks after an outside transaction mined above its block took that nonce:
// the confirmed block shows it, so the kept answer is not adopted.
func TestAKeptAnswerAtAStalePendingCountIsNotAdoptedWhileTheConfirmedBlockShowsItTaken(t *testing.T) {
	fixture := seedPreparationFixture(t)
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 2)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	// Outside transactions at nonce 0 in block 2 and at nonce 1 in block 3; the pending answer stays at 1.
	outside := &fakeOutboundNode{nonce: 1, gasPrice: big.NewInt(1_000_000_000),
		noncesAt: map[common.Hash]uint64{hashes[2]: 1}}
	node := onFullNode(outside, hashes)
	logs := captureLaneLog(t)
	tick := func() {
		asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
			cycle(t, worker, 1)
		})
	}
	tick()
	hashes = confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 3)
	outside.noncesAt[hashes[3]] = 2
	node.grow(hashes)
	tick()
	if kept := loadAddressProofs(t, fixture, 0); strings.Join(kept, ",") != "2/1/1" {
		t.Fatalf("kept %v, want the answer at block 2, sunk now", kept)
	}
	requireHeldByDrift(t, fixture, withdrawalID, outside)
	requireStaleWarning(t, logs, fixture, 2, 3)
}

// One state per network, naming its canonical blocks: the ones a rewind orphaned at the same positions are left out.
func TestTheTreasuryNonceStateNamesOnlyCanonicalBlocks(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip+1)
	hashes := rewindPayoutChain(t, fixture.db, fixture.blockchainID, proofTip, proofTip+1)
	var states []treasuryNonceState
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		if states, err = store.treasuryNonceStates(t.Context(), []uuid.UUID{fixture.blockchainID}, testReorgDepth); err != nil {
			t.Fatal(err)
		}
	})
	sunk, confirmed := strings.ToLower(hashes[proofTip].Hex()), strings.ToLower(hashes[proofTip+1].Hex())
	if len(states) != 1 || states[0].SunkHash == nil || *states[0].SunkHash != sunk ||
		states[0].BlockHash == nil || *states[0].BlockHash != confirmed {
		t.Fatalf("states %+v, want one naming the canonical %s below the depth and %s confirmed", states, sunk, confirmed)
	}
}

// (b) The consumed-nonce door on a full node: the proof is read at the confirmed block and fails the payout only once
// it has sunk below the followed reorg depth. Until then (R8) the door refuses, the schema neither replaces the
// payout's nonce nor releases its holds, and the payout is not read again.
func TestTheConsumedNonceDoorTakesItsProofOnAFullNode(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 1)
	taken := consumedNonceNode(signed)
	node := onFullNode(taken, hashes)
	reconcilePayouts(t, fixture.preparationFixture, node, 1)
	if proofs := loadPayoutProofs(t, fixture.db, fixture.prepared); len(proofs) != 1 || proofs[0].Position != 1 {
		t.Fatalf("proofs %+v, want one at the confirmed block 1", proofs)
	}
	before := loadPayoutLane(t, fixture.db, fixture.prepared.WithdrawalID)
	_, err := failConsumedPayoutAsRuntime(t, fixture.db, consumedPayoutRequest(t, fixture.db,
		fixture.prepared.WithdrawalID))
	var refusal *ops.ConsumedPayoutRefusal
	if !errors.As(err, &refusal) || refusal.Code != ops.ConsumedNonceNotProven {
		t.Fatalf("R8: the door answered %v on a proof a followed reorg can still take, want %s", err,
			ops.ConsumedNonceNotProven)
	}
	testutil.RequireRefusal(t, fixture.db.Exec(`
		UPDATE evm_nonce_allocations SET status = 'replaced', updated_at = clock_timestamp()
		 WHERE withdrawal_id = ?`, fixture.prepared.WithdrawalID).Error, "55000",
		"an EVM nonce allocation is replaced only on proof that another transaction took its nonce",
		"R8: replace a payout's nonce on a proof above the depth")
	testutil.RequireRefusal(t, fixture.db.Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		UPDATE withdrawal_reservations
		   SET status = 'released', release_reason_code = 'nonce_consumed_elsewhere', released_by = 'probe',
		       terminal_at = db_time.now, updated_at = db_time.now
		  FROM db_time
		 WHERE withdrawal_id = ? AND status = 'active'`, fixture.prepared.WithdrawalID).Error, "55000",
		"a payout hold is released for a consumed nonce only once its nonce is proven taken",
		"R8: release a payout's holds on a proof above the depth")
	if after := loadPayoutLane(t, fixture.db, fixture.prepared.WithdrawalID); after != before || after.ActiveHolds != 2 {
		t.Fatalf("a proof above the depth moved the payout from %+v to %+v", before, after)
	}

	// One block on, the proof has sunk: a read at the new confirmed block would be kept too, and none is.
	hashes = confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 2)
	node.grow(hashes)
	reconcilePayouts(t, fixture.preparationFixture, node, 1)
	if proofs := loadPayoutProofs(t, fixture.db, fixture.prepared); len(proofs) != 1 || proofs[0].Position != 1 {
		t.Fatalf("proofs %+v, want only the one at block 1: a proof waiting to sink is not read again", proofs)
	}
	failed, err := failConsumedPayoutAsRuntime(t, fixture.db, consumedPayoutRequest(t, fixture.db,
		fixture.prepared.WithdrawalID))
	if err != nil || failed.ProofBlockPosition != 1 || failed.ReleasedHolds != 2 {
		t.Fatalf("the door answered %+v (%v) once the proof sank, want the payout failed on block 1", failed, err)
	}
	if node.missing != 0 {
		t.Fatalf("the node was asked %d times below the state it keeps", node.missing)
	}
}

// The sends of the fill at nonce 6 since the count given, each one the recorded bytes.
func fillSendsSince(t *testing.T, node *fakeOutboundNode, since int, hash string) int {
	t.Helper()
	sends := 0
	for _, wire := range node.sent[since:] {
		var transaction types.Transaction
		if err := transaction.UnmarshalBinary(wire); err == nil && transaction.Nonce() == 6 {
			if strings.ToLower(transaction.Hash().Hex()) != hash {
				t.Fatal("a second fill was signed at nonce 6")
			}
			sends++
		}
	}
	return sends
}

// (c) MC-1's exit on a full node: a fill the node lost goes out again while the newest block shows its nonce empty,
// and ends only once the proof read at the confirmed block has sunk below the followed reorg depth (R8: not on the
// tick after it is read). The node is never asked below the state it keeps.
func TestAGapFillOnAFullNodeIsSentAgainUntilItsProofSinks(t *testing.T) {
	t.Parallel()
	fixture, prepared, signed := evictedPayoutFixture(t)
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 1)
	empty := evictionNode(signed)
	empty.nonce, empty.canonicalNonce, empty.noncesAt = 6, 6, map[common.Hash]uint64{}
	node := onFullNode(empty, hashes)
	requested, err := requestGapFill(t, fixture.db, prepared.WithdrawalID, 6)
	if err != nil {
		t.Fatal(err)
	}
	reconcilePayouts(t, fixture, node, 1)
	fill := loadGapFill(t, fixture.db, requested.ID)
	if fill.Status != "signed" || fill.TxHash == nil || fillSendsSince(t, empty, 0, *fill.TxHash) != 1 {
		t.Fatalf("the fill is %+v, want signed and sent once", fill)
	}
	for tick := range 2 {
		sends := len(empty.sent)
		reconcilePayouts(t, fixture, node, 1)
		if again := fillSendsSince(t, empty, sends, *fill.TxHash); again != 1 {
			t.Fatalf("tick %d: the lost fill went out %d more times, want once", tick, again)
		}
	}

	// Mined at block 2 beside the payout: the newest block shows the nonce taken, and the proof is read there.
	hashes = confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 2)
	empty.noncesAt[hashes[2]] = 8
	node.grow(hashes)
	for tick := range 2 {
		sends := len(empty.sent)
		reconcilePayouts(t, fixture, node, 1)
		if again := fillSendsSince(t, empty, sends, *fill.TxHash); again != 0 {
			t.Fatalf("tick %d: the fill went out %d more times over a nonce the newest block shows taken", tick, again)
		}
		if fill := loadGapFill(t, fixture.db, requested.ID); fill.Status != "signed" {
			t.Fatalf("R8, tick %d: the fill is %+v while a followed reorg can take its proof's block", tick, fill)
		}
	}
	if proofs := loadAddressProofs(t, fixture, 6); strings.Join(proofs, ",") != "2/8/1" {
		t.Fatalf("proofs for the fill's nonce %v, want one at the confirmed block 2", proofs)
	}

	hashes = confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 3)
	empty.noncesAt[hashes[3]] = 8
	node.grow(hashes)
	reconcilePayouts(t, fixture, node, 1)
	if fill := loadGapFill(t, fixture.db, requested.ID); fill.Status != "filled" {
		t.Fatalf("the fill is %+v once its proof sank, want filled", fill)
	}
	if node.missing != 0 {
		t.Fatalf("the node was asked %d times below the state it keeps", node.missing)
	}
}

// (d) A rewind that orphans the block a proof was read at: nothing acts on that proof, though by its position it
// would have sunk, and a fresh one is read at the new confirmed block and acted on once it sinks.
func TestARewindThatOrphansAProofsBlockLetsOnlyAFreshProofCount(t *testing.T) {
	t.Parallel()
	t.Run("the gate", func(t *testing.T) {
		fixture := seedPreparationFixture(t)
		hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 2)
		withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
		fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
		// Mined at block 1, so the other branch has it too.
		outside := &fakeOutboundNode{nonce: 1, gasPrice: big.NewInt(1_000_000_000)}
		minedOutsideAt(outside, hashes, 1)
		node := onFullNode(outside, hashes)
		run := func() {
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
				cycle(t, worker, 2)
			})
		}
		run()
		if proofs := loadAddressProofs(t, fixture, 0); strings.Join(proofs, ",") != "2/1/1" {
			t.Fatalf("proofs %v, want the answer at the confirmed block 2", proofs)
		}
		// Block 2 is orphaned and the branch runs through 3: position 2 is below the depth now.
		hashes = rewindPayoutChain(t, fixture.db, fixture.blockchainID, 2, 3)
		minedOutsideAt(outside, hashes, 1)
		node.grow(hashes)
		run()
		requireHeldByDrift(t, fixture, withdrawalID, outside)
		if proofs := loadAddressProofs(t, fixture, 0); strings.Join(proofs, ",") != "2/1/1,3/1/1" {
			t.Fatalf("proofs %v, want the orphaned one and a fresh one at the new confirmed block 3", proofs)
		}
		hashes = rewindPayoutChain(t, fixture.db, fixture.blockchainID, 4, 4)
		minedOutsideAt(outside, hashes, 1)
		node.grow(hashes)
		asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
			cycle(t, worker, 1)
		})
		requireSentAtOne(t, fixture, withdrawalID, outside)
		if node.missing != 4 {
			t.Fatalf("the node was asked %d times below the state it keeps, want 4: once per tick that waited", node.missing)
		}
	})

	t.Run("the consumed-nonce door", func(t *testing.T) {
		fixture := seedReconciliationFixture(t)
		signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
		hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 1)
		node := onFullNode(consumedNonceNode(signed), hashes)
		reconcilePayouts(t, fixture.preparationFixture, node, 1)
		door := func() (ops.FailedConsumedPayout, error) {
			return failConsumedPayoutAsRuntime(t, fixture.db, consumedPayoutRequest(t, fixture.db,
				fixture.prepared.WithdrawalID))
		}
		requireNotProven := func(stage string) {
			t.Helper()
			_, err := door()
			var refusal *ops.ConsumedPayoutRefusal
			if !errors.As(err, &refusal) || refusal.Code != ops.ConsumedNonceNotProven {
				t.Fatalf("%s: the door answered %v, want %s", stage, err, ops.ConsumedNonceNotProven)
			}
		}
		// Block 1 is orphaned and the branch runs through 2, where another transaction still took the nonce.
		hashes = rewindPayoutChain(t, fixture.db, fixture.blockchainID, 1, 2)
		node.grow(hashes)
		requireNotProven("the proof's block orphaned")
		reconcilePayouts(t, fixture.preparationFixture, node, 1)
		positions := func() string {
			var proofs []string
			for _, proof := range loadPayoutProofs(t, fixture.db, fixture.prepared) {
				proofs = append(proofs, fmt.Sprint(proof.Position))
			}
			return strings.Join(proofs, ",")
		}
		if got := positions(); got != "1,2" {
			t.Fatalf("proofs at %s, want the orphaned one and a fresh one at the new confirmed block 2", got)
		}
		requireNotProven("the fresh proof not sunk")
		hashes = rewindPayoutChain(t, fixture.db, fixture.blockchainID, 3, 3)
		node.grow(hashes)
		if failed, err := door(); err != nil || failed.ProofBlockPosition != 2 {
			t.Fatalf("the door answered %+v (%v), want the payout failed on the fresh proof at 2", failed, err)
		}
		if node.missing != 0 {
			t.Fatalf("the node was asked %d times below the state it keeps", node.missing)
		}
	})

	t.Run("a gap fill", func(t *testing.T) {
		fixture, prepared, signed := evictedPayoutFixture(t)
		hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 1)
		empty := evictionNode(signed)
		empty.nonce, empty.canonicalNonce, empty.noncesAt = 6, 6, map[common.Hash]uint64{}
		node := onFullNode(empty, hashes)
		requested, err := requestGapFill(t, fixture.db, prepared.WithdrawalID, 6)
		if err != nil {
			t.Fatal(err)
		}
		reconcilePayouts(t, fixture, node, 1)
		fill := loadGapFill(t, fixture.db, requested.ID)
		if fill.Status != "signed" || fill.TxHash == nil {
			t.Fatalf("the fill is %+v, want signed", fill)
		}
		hashes = confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 2)
		empty.noncesAt[hashes[2]] = 8
		node.grow(hashes)
		reconcilePayouts(t, fixture, node, 1)
		// Block 2 is orphaned and the branch runs through 3 without the fill: its nonce is empty again.
		hashes = rewindPayoutChain(t, fixture.db, fixture.blockchainID, 2, 3)
		node.grow(hashes)
		sends := len(empty.sent)
		reconcilePayouts(t, fixture, node, 1)
		if fill := loadGapFill(t, fixture.db, requested.ID); fill.Status != "signed" ||
			fillSendsSince(t, empty, sends, *fill.TxHash) != 1 {
			t.Fatalf("the fill is %+v after the rewind took its proof's block, want signed and sent again", fill)
		}
		// Mined again at 4: a fresh proof there ends the fill once it sinks.
		for _, tip := range []int64{4, 5} {
			hashes = rewindPayoutChain(t, fixture.db, fixture.blockchainID, tip, tip)
			empty.noncesAt[hashes[tip]] = 8
			node.grow(hashes)
			reconcilePayouts(t, fixture, node, 1)
		}
		if proofs := loadAddressProofs(t, fixture, 6); strings.Join(proofs, ",") != "2/8/1,4/8/1" {
			t.Fatalf("proofs for the fill's nonce %v, want the orphaned one and a fresh one at 4", proofs)
		}
		if fill := loadGapFill(t, fixture.db, requested.ID); fill.Status != "filled" {
			t.Fatalf("the fill is %+v once its fresh proof sank, want filled", fill)
		}
		if node.missing != 0 {
			t.Fatalf("the node was asked %d times below the state it keeps", node.missing)
		}
	})
}
