package evmoutbound

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A chain through proofTip leaves its proof block at proofPosition, the newest no followed reorg can take.
const (
	proofTip      = testReorgDepth + 1
	proofPosition = proofTip - testReorgDepth
)

// The gateway's own cursor at next: every nonce below it is one the gateway signed.
func seedNonceCursor(t *testing.T, fixture preparationFixture, next uint64) {
	t.Helper()
	testutil.MustExec(t, fixture.db, `
		INSERT INTO evm_account_nonce_states (id, blockchain_id, address, next_nonce, version)
		VALUES (?, ?, ?, ?::numeric, 0)`,
		uuid.New(), fixture.blockchainID, fixture.signerAddress, strconv.FormatUint(next, 10))
}

// One payout of 1.0 waiting on its treasury's nonce gate: a chain through tip at one confirmation, and the gateway's own
// cursor where it signed before.
type nonceGate struct {
	preparationFixture
	t      *testing.T
	payout uuid.UUID
	hashes map[int64]common.Hash
	node   *fakeOutboundNode
	// What the worker asks: node, or one that keeps less state around it.
	rpc NodeRPC
	// Zero keeps the worker's own.
	observationTimeout time.Duration
}

func newNonceGate(t *testing.T, tip int64, cursor uint64, node *fakeOutboundNode) *nonceGate {
	t.Helper()
	g := &nonceGate{preparationFixture: seedPreparationFixture(t), t: t, node: node, rpc: node}
	node.gasPrice, node.noncesAt = big.NewInt(1_000_000_000), map[common.Hash]uint64{}
	if cursor > 0 {
		seedNonceCursor(t, g.preparationFixture, cursor)
	}
	g.confirm(tip)
	g.payout = createPreparationWithdrawal(t, g.preparationFixture, g.nativeAssetID, "1.0")
	fundPreparationAccount(t, g.preparationFixture, g.nativeAssetID, "5")
	return g
}

func (g *nonceGate) confirm(tip int64) {
	g.t.Helper()
	g.hashes = confirmPayoutChain(g.t, g.db, g.blockchainID, 1, tip)
}

// Ticks of one new worker as the runtime role; the failed ones' errors come back.
func (g *nonceGate) try(ticks int) []error {
	g.t.Helper()
	var failed []error
	asRuntime(g.t, g.preparationFixture, map[uuid.UUID]NodeRPC{g.blockchainID: g.rpc}, func(worker *Worker) {
		if g.observationTimeout > 0 {
			worker.observationTimeout = g.observationTimeout
		}
		for range ticks {
			if err := worker.ProcessNext(g.t.Context()); err != nil {
				failed = append(failed, err)
			}
		}
	})
	return failed
}

func (g *nonceGate) tick(ticks int) {
	g.t.Helper()
	if failed := g.try(ticks); len(failed) != 0 {
		g.t.Fatalf("%d of %d ticks failed: %v", len(failed), ticks, errors.Join(failed...))
	}
}

// Held unclaimed by the one drift row TreasuryNonceDrift's series reads while it is fresh, with no attempt spent, and
// named so in the public API.
func (g *nonceGate) requireHeld(pending, next uint64) {
	g.t.Helper()
	if state := payoutState(g.t, g.preparationFixture, g.payout); state != "queued/0/"+treasuryNonceDriftCode+"/0/0" ||
		len(g.node.sent) != 0 {
		g.t.Fatalf("the payout is %s after sends at %v, want it waiting unclaimed under %s", state,
			sentNonces(g.t, g.node), treasuryNonceDriftCode)
	}
	if reason := apiWaitingReason(g.t, g.db, g.blockchainID, g.payout); reason != treasuryNonceDriftCode {
		g.t.Fatalf("the API says the payout waits for %q, want %s", reason, treasuryNonceDriftCode)
	}
	want := nonceDrift{Pending: fmt.Sprint(pending), Next: fmt.Sprint(next), Fresh: true}
	if drifts := loadNonceDrifts(g.t, g.db, g.blockchainID); len(drifts) != 1 || drifts[0] != want {
		g.t.Fatalf("the drift is recorded as %+v, want %+v", drifts, want)
	}
}

func (g *nonceGate) requireSent(nonce uint64) {
	g.t.Helper()
	if nonces := sentNonces(g.t, g.node); len(nonces) != 1 || nonces[0] != nonce {
		g.t.Fatalf("sent at %v, want one payout at nonce %d", nonces, nonce)
	}
	if state := payoutState(g.t, g.preparationFixture, g.payout); !strings.HasPrefix(state, "broadcast/1/") {
		g.t.Fatalf("the payout is %s, want broadcast on its first attempt", state)
	}
	if drifts := loadNonceDrifts(g.t, g.db, g.blockchainID); len(drifts) != 0 {
		g.t.Fatalf("the drift outlived its nonce: %+v", drifts)
	}
}

func (g *nonceGate) requireProofs(nonce uint64, want ...string) {
	g.t.Helper()
	if proofs := loadAddressProofs(g.t, g.preparationFixture, nonce); !slices.Equal(proofs, want) {
		g.t.Fatalf("proofs for nonce %d: %v, want %v", nonce, proofs, want)
	}
}

// The stale-pending warning names the network, both nonces, the block that shows pending taken, and the runbook.
func (g *nonceGate) requireStaleWarning(logs *bytes.Buffer, pending, account uint64, position int64) {
	g.t.Helper()
	want := fmt.Sprintf("blockchain_id=%s pending_nonce=%d account_nonce=%d block_position=%d", g.blockchainID, pending,
		account, position)
	if !strings.Contains(logs.String(), "a stale EVM treasury pending nonce, one the chain has already taken") ||
		!strings.Contains(logs.String(), "alerts/payouts#treasurynoncedrift") || !strings.Contains(logs.String(), want) {
		g.t.Fatalf("logged %s; want the stale pending nonce warned with %s", logs.String(), want)
	}
}

// loadAddressProofs' spelling of an answer kept at position.
func proofAt(position int64, account uint64) string {
	return fmt.Sprintf("%d/%d/%d", position, account, testReorgDepth)
}

type nonceDrift struct {
	Pending string `gorm:"column:pending_nonce"`
	Next    string `gorm:"column:next_nonce"`
	// Within what TreasuryNonceDrift reads.
	Fresh bool `gorm:"column:fresh"`
}

func loadNonceDrifts(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) []nonceDrift {
	t.Helper()
	var drifts []nonceDrift
	if err := db.Raw(`SELECT pending_nonce::text AS pending_nonce, next_nonce::text AS next_nonce,
		       observed_at > clock_timestamp() - interval '15 minutes' AS fresh
		  FROM evm_treasury_nonce_drifts WHERE blockchain_id = ?`, blockchainID).Scan(&drifts).Error; err != nil {
		t.Fatal(err)
	}
	return drifts
}

// The proofs recorded at the treasury for nonce, with the depth each names.
func loadAddressProofs(t *testing.T, fixture preparationFixture, nonce uint64) []string {
	t.Helper()
	var proofs []string
	if err := fixture.db.Raw(`
		SELECT block_position || '/' || account_nonce || '/' || followed_reorg_depth
		  FROM evm_nonce_consumption_proofs
		 WHERE blockchain_id = ? AND address = ? AND nonce = ?::numeric ORDER BY block_position`,
		fixture.blockchainID, fixture.signerAddress, strconv.FormatUint(nonce, 10)).Scan(&proofs).Error; err != nil {
		t.Fatal(err)
	}
	return proofs
}

func sentNonces(t *testing.T, node *fakeOutboundNode) []uint64 {
	t.Helper()
	nonces := make([]uint64, 0, len(node.sent))
	for _, wire := range node.sent {
		var signed types.Transaction
		if err := signed.UnmarshalBinary(wire); err != nil {
			t.Fatal(err)
		}
		nonces = append(nonces, signed.Nonce())
	}
	return nonces
}

// A treasury transaction the gateway never signed sits pending at the chain's nonce. Signing above it could
// leave a nonce nothing fills, so the network's payouts wait unclaimed, named, until the node drops it, or it is mined
// and the nonce read at the confirmed block reaches it and that block sinks below the followed reorg depth; then the
// payout is signed at the nonce the chain is really at.
func TestAnOutOfBandPendingNonceHoldsPayoutsBackUntilItIsSpentDeep(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mined bool
		// The node's pending answer once the outside transaction has gone one way or the other.
		pending   uint64
		wantNonce uint64
		wantProof []string
	}{
		"the node drops it": {pending: 0, wantNonce: 0},
		"it is mined and its proof sinks below the followed reorg depth": {mined: true, pending: 1, wantNonce: 1,
			wantProof: []string{"2/1/1"}},
	} {
		t.Run(name, func(t *testing.T) {
			// Pending 1 over a chain nonce of 0; mined, it is at the tip, which the count confirms and a followed
			// reorg can still take.
			g := newNonceGate(t, proofTip, 0, &fakeOutboundNode{nonce: 1})
			if tc.mined {
				g.node.noncesAt[g.hashes[proofTip]] = 1
			}
			g.tick(3)
			g.requireHeld(1, 0)
			// Read once at the confirmed block and kept; it counts only once that block sinks.
			g.requireProofs(0, tc.wantProof...)

			g.node.nonce = tc.pending
			g.confirm(proofTip + 1)
			g.node.noncesAt[g.hashes[proofTip+1]] = g.node.noncesAt[g.hashes[proofTip]]
			g.tick(1)
			g.requireSent(tc.wantNonce)
			g.requireProofs(0, tc.wantProof...)
		})
	}
}

// An outside treasury transaction mined long before the network's first payout: a node that keeps the account's state
// below the followed reorg depth proves it there, so the payout goes out on the first tick, above it.
func TestAnOutsideNonceAlreadyBelowTheReorgDepthIsAdoptedOnTheFirstTick(t *testing.T) {
	t.Parallel()
	// Every block the scanner holds already counts the outside transaction.
	g := newNonceGate(t, proofTip, 0, &fakeOutboundNode{nonce: 1, canonicalNonce: 1})
	g.tick(1)
	g.requireSent(1)
	g.requireProofs(0, proofAt(proofPosition, 1))
}

// The sends of a lost database, already below the followed reorg depth: while the recovery is open nothing is prepared,
// so the gate keeps the answer itself, once however many ticks and blocks follow, and the accept reads it.
func TestARecoveryKeepsTheNonceItReadBelowTheReorgDepthOnce(t *testing.T) {
	t.Parallel()
	g := newNonceGate(t, proofTip, 1, &fakeOutboundNode{nonce: 3, canonicalNonce: 3})
	testutil.OpenRecoveryHold(t, g.db)
	for tip := int64(proofTip); tip < proofTip+10; tip++ {
		g.confirm(tip)
		g.tick(3)
	}
	g.requireProofs(2, proofAt(proofPosition, 3))
	var kept string
	if err := g.db.Raw(`SELECT (SELECT count(*) FROM evm_nonce_consumption_proofs) || ' answer, ' ||
		(SELECT count(*) FROM recovery_send_readings) || ' reading, ' ||
		(SELECT count(*) FROM evm_treasury_nonce_drifts) || ' drift'`).Scan(&kept).Error; err != nil ||
		kept != "1 answer, 1 reading, 0 drift" {
		t.Fatalf("ten blocks and thirty ticks kept %s (%v)", kept, err)
	}
	if state := payoutState(t, g.preparationFixture, g.payout); !strings.HasPrefix(state, "queued/0/") || len(g.node.sent) != 0 {
		t.Fatalf("during the recovery the payout is %s after %d sends", state, len(g.node.sent))
	}
}

// A stale pending answer below the account nonce the node reports (a lagging backend): signing at it reuses a taken
// nonce, so the payouts wait named, also once that answer has sunk, and go out at the fresh one.
func TestAStalePendingAnswerBelowTheAccountNonceWaitsForAFreshOne(t *testing.T) {
	t.Parallel()
	g := newNonceGate(t, proofTip, 0, &fakeOutboundNode{nonce: 1, canonicalNonce: 2})
	g.tick(1)
	g.requireHeld(1, 0)
	g.confirm(proofTip + 1)
	g.tick(1)
	g.requireHeld(1, 0)

	g.node.nonce = 2
	g.tick(1)
	g.requireSent(2)
}

// A stale pending count equal to the answer below the reorg depth, its nonce taken by an outside transaction mined
// after that block: the confirmed block shows it, so the payouts wait named and go out at the fresh count.
func TestAStalePendingCountEqualToTheAnswerBelowTheDepthWaitsWhileTheConfirmedBlockShowsItTaken(t *testing.T) {
	g := newNonceGate(t, proofTip, 0, &fakeOutboundNode{nonce: 1})
	g.node.noncesAt[g.hashes[proofPosition]], g.node.noncesAt[g.hashes[proofTip]] = 1, 2
	logs := captureLaneLog(t)
	g.tick(1)
	g.requireHeld(1, 0)
	g.requireStaleWarning(logs, 1, 2, proofTip)

	// The node answers fresh, and the block that took nonce 1 sinks below the depth.
	g.node.nonce = 2
	g.confirm(proofTip + 1)
	g.node.noncesAt[g.hashes[proofTip+1]] = 2
	g.tick(1)
	g.requireSent(2)
}

// N6: a stale count at or below the gateway's next nonce, whose nonce an outside transaction took by the confirmed
// block. The one read there holds the payouts, the drift naming the nonce it shows, and they go out at the fresh count.
func TestAStaleCountAtOrBelowTheCursorWaitsWhileTheConfirmedBlockShowsItsNonceTaken(t *testing.T) {
	for name, tc := range map[string]struct {
		cursor, pending uint64
		// The account nonce at the block below the followed reorg depth and at the confirmed block.
		sunk, confirmed uint64
	}{
		"the count at the cursor":                {cursor: 1, pending: 1, sunk: 1, confirmed: 2},
		"the count below it, two outside nonces": {cursor: 3, pending: 2, sunk: 3, confirmed: 5},
	} {
		t.Run(name, func(t *testing.T) {
			// A block not named answers above every nonce here.
			g := newNonceGate(t, proofTip, tc.cursor, &fakeOutboundNode{nonce: tc.pending, canonicalNonce: 99})
			g.node.noncesAt[g.hashes[proofPosition]], g.node.noncesAt[g.hashes[proofTip]] = tc.sunk, tc.confirmed
			logs := captureLaneLog(t)
			g.tick(1)
			g.requireHeld(tc.confirmed, tc.cursor)
			if reads := g.node.nonceReads; len(reads) != 1 || reads[0].BlockHash == nil ||
				*reads[0].BlockHash != g.hashes[proofTip] || !reads[0].RequireCanonical {
				t.Fatalf("the nonce was read at %+v, want once at the confirmed block", reads)
			}
			g.requireStaleWarning(logs, tc.pending, tc.confirmed, proofTip)

			// The node answers fresh; one block on, its answer below the depth adopts the nonce.
			g.node.nonce = tc.confirmed
			g.confirm(proofTip + 1)
			g.node.noncesAt[g.hashes[proofTip+1]] = tc.confirmed
			g.tick(1)
			g.requireSent(tc.confirmed)
		})
	}
}

// The cursor path's one read: on each tick while payouts wait, at the confirmed block, and none while nothing waits. An
// answer there at or below the gateway's next nonce signs at it as before.
func TestEachPayoutTickReadsTheConfirmedBlockOnceAndSignsAtAFreeCursor(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ cursor, pending, confirmed uint64 }{
		"the confirmed block at the cursor": {cursor: 2, pending: 2, confirmed: 2},
		// The gateway's own nonce 4 is not confirmed yet, and the count lags it: no nonce is outside.
		"a lagging count below the gateway's nonces": {cursor: 5, pending: 3, confirmed: 4},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := seedPreparationFixture(t)
			seedNonceCursor(t, fixture, tc.cursor)
			hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip)
			fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
			node := &fakeOutboundNode{nonce: tc.pending, canonicalNonce: 99, gasPrice: big.NewInt(1_000_000_000),
				noncesAt: map[common.Hash]uint64{hashes[proofTip]: tc.confirmed}}
			run := func(ticks int) {
				asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
					cycle(t, worker, ticks)
				})
			}
			run(1)
			if len(node.nonceReads) != 0 {
				t.Fatalf("read the nonce %d times with no payout waiting", len(node.nonceReads))
			}
			first := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
			second := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
			// The first goes out; the second waits behind it on the next two ticks.
			run(3)
			if nonces := sentNonces(t, node); len(nonces) != 1 || nonces[0] != tc.cursor {
				t.Fatalf("sent at %v, want the first payout at the cursor %d", nonces, tc.cursor)
			}
			if state := payoutState(t, fixture, first); !strings.HasPrefix(state, "broadcast/1/") {
				t.Fatalf("the first payout is %s, want broadcast on its first attempt", state)
			}
			if state := payoutState(t, fixture, second); state != "queued/0/-/0/0" {
				t.Fatalf("the second payout is %s, want it queued behind the first", state)
			}
			if len(node.nonceReads) != 3 {
				t.Fatalf("the nonce was read %d times over three ticks with payouts waiting, want 3: %+v",
					len(node.nonceReads), node.nonceReads)
			}
			for _, read := range node.nonceReads {
				if read.BlockHash == nil || *read.BlockHash != hashes[proofTip] || !read.RequireCanonical {
					t.Fatalf("the nonce was read at %+v, want the confirmed block", read)
				}
			}
		})
	}
}

// The cursor path fails open: while the read at the confirmed block goes unanswered the payout is signed at the cursor
// as before, warned once per outage and not per tick, and once more for an outage after the read has answered.
func TestAnUnansweredReadAtTheConfirmedBlockSignsAtTheCursorWarnedOncePerOutage(t *testing.T) {
	for _, cause := range []string{"refused", "hangs", "no confirmed block"} {
		t.Run(cause, func(t *testing.T) {
			fixture := seedPreparationFixture(t)
			seedNonceCursor(t, fixture, 2)
			first := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
			createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
			fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
			answering := &fakeOutboundNode{nonce: 2, canonicalNonce: 2, gasPrice: big.NewInt(1_000_000_000)}
			var node NodeRPC = answering
			var down func(bool)
			named := "read the EVM treasury nonce at the confirmed block: EVM node request failed"
			switch cause {
			case "refused":
				hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip)
				pruned := &prunedStateNode{fakeOutboundNode: answering, pruned: map[common.Hash]bool{}}
				node, down = pruned, func(on bool) { pruned.pruned[hashes[proofTip]] = on }
			case "hangs":
				hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip)
				hanging := &hangingStateNode{fakeOutboundNode: answering}
				node, down = hanging, func(on bool) {
					hanging.hang = common.Hash{}
					if on {
						hanging.hang = hashes[proofTip]
					}
				}
			default:
				named = "the scanner holds no canonical block at the confirmed position yet"
				// None until the scanner confirms a block, as after a fresh anchor; a rewind leaves none again.
				down = func(on bool) {
					if !on {
						confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip)
						return
					}
					testutil.MustExec(t, fixture.db, `UPDATE chain_blocks SET status = 'orphaned'
						WHERE blockchain_id = ? AND position = ?`, fixture.blockchainID, proofTip)
				}
			}
			logs := captureLaneLog(t)
			warned := func() int {
				return strings.Count(logs.String(), "the EVM treasury nonce at the confirmed block went unread")
			}
			// One worker throughout, as a process runs it.
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
				worker.observationTimeout = 250 * time.Millisecond
				down(true)
				cycle(t, worker, 2)
				if nonces := sentNonces(t, answering); len(nonces) != 1 || nonces[0] != 2 {
					t.Fatalf("sent at %v, want the first payout at the cursor 2, as without the read", nonces)
				}
				if warned() != 1 {
					t.Fatalf("warned %d times over two ticks of one outage, want once: %s", warned(), logs.String())
				}
				down(false)
				cycle(t, worker, 1)
				down(true)
				cycle(t, worker, 1)
			})
			answered := strings.Count(logs.String(), "the EVM treasury nonce at the confirmed block reads again")
			if warned() != 2 || answered != 1 {
				t.Fatalf("logged %s; want two outages warned, with the read answering once between them", logs.String())
			}
			want := fmt.Sprintf("blockchain_id=%s next_nonce=2 error=%q", fixture.blockchainID, named)
			if !strings.Contains(logs.String(), want) {
				t.Fatalf("logged %s; want the outage named with %s", logs.String(), want)
			}
			if state := payoutState(t, fixture, first); !strings.HasPrefix(state, "broadcast/1/") {
				t.Fatalf("the first payout is %s, want broadcast on its first attempt", state)
			}
			if drifts := loadNonceDrifts(t, fixture.db, fixture.blockchainID); len(drifts) != 0 {
				t.Fatalf("an unread confirmed block recorded a drift: %+v", drifts)
			}
		})
	}
}

// An outage is per network: one network's unread confirmed block neither silences another's warning nor its payout.
func TestAnUnreadConfirmedBlockIsWarnedOncePerNetwork(t *testing.T) {
	first := seedPreparationFixture(t)
	second := seedPreparationNetwork(t, first.db, "8454")
	nodes := map[uuid.UUID]*fakeOutboundNode{}
	runtime := map[uuid.UUID]NodeRPC{}
	for _, network := range []preparationFixture{first, second} {
		createPreparationWithdrawal(t, network, network.nativeAssetID, "1.0")
		fundPreparationAccount(t, network, network.nativeAssetID, "5")
		nodes[network.blockchainID] = &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)}
		runtime[network.blockchainID] = nodes[network.blockchainID]
	}
	logs := captureLaneLog(t)
	// Neither scanner confirms a block yet; one payout goes out per tick.
	asRuntime(t, first, runtime, func(worker *Worker) { cycle(t, worker, 2) })
	for _, network := range []preparationFixture{first, second} {
		want := fmt.Sprintf("blockchain_id=%s next_nonce=0 error=%q", network.blockchainID,
			"the scanner holds no canonical block at the confirmed position yet")
		if warned := strings.Count(logs.String(), want); warned != 1 {
			t.Fatalf("warned %d times with %s, want once: %s", warned, want, logs.String())
		}
		if nonces := sentNonces(t, nodes[network.blockchainID]); len(nonces) != 1 || nonces[0] != 0 {
			t.Fatalf("network %s sent at %v, want its payout at its cursor 0", network.blockchainID, nonces)
		}
	}
}

// An answer kept at a canonical block that shows the cursor's nonce taken holds
// the payouts on a tick the confirmed block cannot be read, where the cursor path fails open otherwise; the drift row
// stays, and they go out at the fresh count.
func TestAnAnswerKeptEarlierHoldsThePayoutsWhileTheConfirmedBlockGoesUnread(t *testing.T) {
	for name, firstPending := range map[string]uint64{
		// A count at the cursor takes the cursor path, which keeps its answer above the cursor.
		"kept by the cursor path": 1,
		// A fresh count takes the adoption path, which keeps the answer at the confirmed block.
		"kept by the adoption path": 2,
	} {
		t.Run(name, func(t *testing.T) {
			// The gateway signed nonce 0; an outside transaction took nonce 1 by the confirmed block.
			g := newNonceGate(t, proofTip, 1, &fakeOutboundNode{nonce: firstPending, canonicalNonce: 99})
			g.node.noncesAt[g.hashes[proofPosition]], g.node.noncesAt[g.hashes[proofTip]] = 1, 2
			node := &prunedStateNode{fakeOutboundNode: g.node, pruned: map[common.Hash]bool{}}
			g.rpc = node
			logs := captureLaneLog(t)
			g.tick(1)
			g.requireProofs(1, proofAt(proofTip, 2))

			// A lagging backend answers the count at the cursor and cannot answer at the confirmed block.
			g.node.nonce = 1
			node.pruned[g.hashes[proofTip]] = true
			g.tick(2)
			g.requireHeld(2, 1)
			g.requireStaleWarning(logs, 1, 2, proofTip)
			if strings.Contains(logs.String(), "the EVM treasury nonce at the confirmed block went unread") {
				t.Fatalf("logged %s; want no fail-open warning", logs.String())
			}

			// The node answers fresh again; one block on, the kept answer has sunk and the payout adopts nonce 2.
			g.node.nonce = 2
			node.pruned[g.hashes[proofTip]] = false
			g.confirm(proofTip + 1)
			g.node.noncesAt[g.hashes[proofTip+1]] = 2
			g.tick(1)
			g.requireSent(2)
		})
	}
}

// A kept answer holds the payouts, and a node hangs on the newer confirmed block. The hold stays named, its row fresh for
// TreasuryNonceDrift, and a payout created meanwhile is named too.
func TestANodeThatHangsAtANewerConfirmedBlockLeavesTheHoldNamedAndFresh(t *testing.T) {
	t.Parallel()
	g := newNonceGate(t, proofTip, 1, &fakeOutboundNode{nonce: 1, canonicalNonce: 2})
	g.tick(1)
	g.requireHeld(2, 1)
	g.confirm(proofTip + 1)
	g.rpc = &hangingStateNode{fakeOutboundNode: g.node, hang: g.hashes[proofTip+1]}
	g.observationTimeout = 250 * time.Millisecond
	testutil.MustExec(t, g.db, `UPDATE evm_treasury_nonce_drifts SET observed_at = observed_at - interval '20 minutes'`)
	later := createPreparationWithdrawal(t, g.preparationFixture, g.nativeAssetID, "1.0")
	g.tick(1)
	g.requireHeld(2, 1)
	if state := payoutState(t, g.preparationFixture, later); state != "queued/0/"+treasuryNonceDriftCode+"/0/0" {
		t.Fatalf("the payout created meanwhile is %s, want it named %s", state, treasuryNonceDriftCode)
	}
}

// A gate whose own read fails while the node answers the cursor's nonce holds the network for that error alone: no nonce
// drifted, so nothing is recorded or named as one.
func TestAReadThatFailsAtTheCursorsNonceRecordsNoDrift(t *testing.T) {
	t.Parallel()
	for name, failing := range map[string]int{"the answers above both counts": 1, "the answer past the cursor": 2} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newNonceGate(t, proofTip, 1, &fakeOutboundNode{nonce: 1, canonicalNonce: 1})
			asRuntime(t, g.preparationFixture, map[uuid.UUID]NodeRPC{g.blockchainID: g.rpc}, func(worker *Worker) {
				lost, reads := errors.New("the database went away"), 0
				if err := worker.store.db.Callback().Row().Before("gorm:row").Register("test:lose-a-kept-answer", func(tx *gorm.DB) {
					if strings.Contains(tx.Statement.SQL.String(), "proof.account_nonce >") {
						if reads++; reads == failing {
							_ = tx.AddError(lost)
						}
					}
				}); err != nil {
					t.Fatal(err)
				}
				if err := worker.ProcessNext(t.Context()); !errors.Is(err, lost) || strings.Contains(err.Error(), "drift") {
					t.Fatalf("the tick failed with %v, want the lost read alone", err)
				}
				if state := payoutState(t, g.preparationFixture, g.payout); state != "queued/0/-/0/0" || len(g.node.sent) != 0 {
					t.Fatalf("the payout is %s after %d sends, want it queued, unnamed and unsent", state, len(g.node.sent))
				}
				if err := worker.ProcessNext(t.Context()); err != nil {
					t.Fatal(err)
				}
			})
			g.requireSent(1)
		})
	}
}

// Under the lock the preparation refuses a nonce an answer kept since the gate read shows taken, at a canonical block,
// a count-only one included (the sweep's consumed legs keep those); an answer that shows only lower nonces taken, or
// one at a block a rewind orphaned, signs.
func TestPreparationRefusesANonceAKeptAnswerShowsTaken(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		account  uint64
		depth    uint64
		orphaned bool
		wantErr  bool
	}{
		"an answer past the nonce to sign at":    {account: 3, depth: testReorgDepth, wantErr: true},
		"a count-only answer past it":            {account: 3, wantErr: true},
		"an answer at it":                        {account: 2, depth: testReorgDepth},
		"an answer past it at an orphaned block": {account: 3, depth: testReorgDepth, orphaned: true},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := seedPreparationFixture(t)
			hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip)
			seedNonceCursor(t, fixture, 2)
			var block uuid.UUID
			if err := fixture.db.Raw(`SELECT id FROM chain_blocks WHERE blockchain_id = ? AND position = ?`,
				fixture.blockchainID, proofTip).Row().Scan(&block); err != nil {
				t.Fatal(err)
			}
			if err := RecordNonceConsumption(fixture.db, ConsumedNonceCheck{
				BlockchainID: fixture.blockchainID, Address: fixture.signerAddress, Nonce: "1", BlockID: block,
				BlockPosition: proofTip, BlockHash: strings.ToLower(hashes[proofTip].Hex()), ReorgDepth: tc.depth,
			}, tc.account, preparationProviderID, "proof-test"); err != nil {
				t.Fatal(err)
			}
			if tc.orphaned {
				testutil.MustExec(t, fixture.db, `UPDATE chain_blocks SET status = 'orphaned' WHERE id = ?`, block)
			}
			withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
			fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
			lease := claimPreparationWithdrawal(t, fixture, withdrawalID, 2*time.Minute).Lease
			var (
				prepared PreparedSignedAttempt
				err      error
			)
			testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				store, storeErr := NewStore(runtime)
				if storeErr != nil {
					t.Fatal(storeErr)
				}
				prepared, err = store.PrepareSignedAttempt(t.Context(), lease, testWallet(t, strings.Repeat("1", 64)),
					SignedAttemptEstimate{ObservedPendingNonce: 2, GasLimit: 21_000,
						LegacyGasPrice: big.NewInt(1_000_000_000), ProviderID: preparationProviderID})
			})
			if tc.wantErr {
				if !errors.Is(err, ErrNonceDrift) {
					t.Fatalf("prepared %+v (%v) at a nonce a kept answer shows taken, want %v", prepared, err, ErrNonceDrift)
				}
				return
			}
			if err != nil || prepared.Nonce != 2 {
				t.Fatalf("prepared %+v (%v), want nonce 2", prepared, err)
			}
		})
	}
}

// A confirmed position the scanner holds no canonical block at leaves an adoption nothing to check: the payouts wait
// named until it holds one there.
func TestAnAdoptionWithNoConfirmedBlockToCheckWaits(t *testing.T) {
	t.Parallel()
	g := newNonceGate(t, proofTip, 0, &fakeOutboundNode{nonce: 1, canonicalNonce: 1})
	testutil.MustExec(t, g.db, `UPDATE chain_blocks SET status = 'orphaned'
		WHERE blockchain_id = ? AND position = ?`, g.blockchainID, proofTip)
	g.tick(1)
	g.requireHeld(1, 0)
	// Nor is there one to keep an answer at, for a count the block below the followed reorg depth does not reach.
	g.node.nonce = 2
	g.tick(1)
	g.requireHeld(2, 0)
	g.node.nonce = 1
	rewindPayoutChain(t, g.db, g.blockchainID, proofTip, proofTip)
	g.tick(1)
	g.requireSent(1)
}

// 5 taken at the block below the followed reorg depth, 0 at the newer confirmed one. Nonces only grow, so one
// answer is false: adopting 5 moved the cursor past nonces no block can take before 0-4 are filled, for good.
func TestAnAdoptionContradictedByTheNewerConfirmedBlockIsHeld(t *testing.T) {
	g := newNonceGate(t, proofTip, 0, &fakeOutboundNode{nonce: 5})
	g.node.noncesAt[g.hashes[proofPosition]] = 5
	logs := captureLaneLog(t)
	g.tick(1)
	g.requireHeld(5, 0)
	var cursor string
	if err := g.db.Raw(`SELECT COALESCE((SELECT next_nonce::text FROM evm_account_nonce_states
		WHERE blockchain_id = ? AND address = ?), 'none')`, g.blockchainID, g.signerAddress).
		Scan(&cursor).Error; err != nil {
		t.Fatal(err)
	}
	if cursor != "none" && cursor != "0" {
		t.Fatalf("the cursor moved to %s on a contradicted answer", cursor)
	}
	want := fmt.Sprintf("blockchain_id=%s provider=%s pending_nonce=5 account_nonce=0 block_position=%d",
		g.blockchainID, preparationProviderID, proofTip)
	if !strings.Contains(logs.String(), "below the one an older block showed") || !strings.Contains(logs.String(), want) {
		t.Fatalf("logged %s; want the contradiction warned with %s", logs.String(), want)
	}
}

// A treasury nonce the gateway did not allocate holds back its own network's payouts and no other network's.
func TestAnEVMTreasuryNonceDriftDoesNotStallAnotherNetwork(t *testing.T) {
	t.Parallel()
	drifted := seedPreparationFixture(t)
	up := seedPreparationNetwork(t, drifted.db, "8454")
	held := createPreparationWithdrawal(t, drifted, drifted.nativeAssetID, "1.0")
	fundPreparationAccount(t, drifted, drifted.nativeAssetID, "5")
	paid := createPreparationWithdrawal(t, up, up.nativeAssetID, "1.0")
	fundPreparationAccount(t, up, up.nativeAssetID, "5")
	driftedNode := &fakeOutboundNode{nonce: 1, gasPrice: big.NewInt(1_000_000_000)}
	upNode := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)}
	asRuntime(t, drifted, map[uuid.UUID]NodeRPC{drifted.blockchainID: driftedNode, up.blockchainID: upNode},
		func(worker *Worker) { cycle(t, worker, 2) })
	if state := payoutState(t, drifted, held); state != "queued/0/"+treasuryNonceDriftCode+"/0/0" ||
		len(driftedNode.sent) != 0 {
		t.Fatalf("the drifted network's payout is %s after %d sends, want it held back", state, len(driftedNode.sent))
	}
	if state := payoutState(t, up, paid); !strings.HasPrefix(state, "broadcast/1/") || len(upNode.sent) != 1 {
		t.Fatalf("the other network's payout is %s after %d sends, want it broadcast", state, len(upNode.sent))
	}
}

// An existing cursor is protected the same way: a pending nonce above it with no deep proof claims nothing.
func TestAPendingNonceAboveTheCursorClaimsNothingWithoutADeepProof(t *testing.T) {
	t.Parallel()
	g := newNonceGate(t, proofTip, 3, &fakeOutboundNode{nonce: 4, canonicalNonce: 3})
	g.tick(2)
	g.requireHeld(4, 3)
	// Control: the node agrees with the cursor, and the payout goes out at it.
	g.node.nonce = 3
	g.tick(1)
	g.requireSent(3)
}

// Under the lock the schema's cursor decides: a pending nonce above it is adopted only on a canonical block below the
// followed reorg depth whose account nonce reaches it, and that answer is kept as the proof.
func TestPreparationAdoptsAPendingNonceAboveTheCursorOnlyOnADeepProof(t *testing.T) {
	t.Parallel()
	type block struct {
		ID       uuid.UUID `gorm:"column:id"`
		Position int64     `gorm:"column:position"`
		Hash     string    `gorm:"column:block_hash"`
	}
	for name, tc := range map[string]struct {
		spent    func(deep, shallow block) *AccountNonceAt
		wantErr  bool
		wantNext string
	}{
		"no proof": {spent: func(block, block) *AccountNonceAt { return nil }, wantErr: true},
		"a proof short of the pending nonce": {spent: func(deep, _ block) *AccountNonceAt {
			return &AccountNonceAt{BlockID: deep.ID, BlockPosition: deep.Position, BlockHash: deep.Hash,
				ReorgDepth: testReorgDepth, Nonce: 4}
		}, wantErr: true},
		// The chain took the pending nonce already: the pending answer is stale.
		"a proof past the pending nonce": {spent: func(deep, _ block) *AccountNonceAt {
			return &AccountNonceAt{BlockID: deep.ID, BlockPosition: deep.Position, BlockHash: deep.Hash,
				ReorgDepth: testReorgDepth, Nonce: 6}
		}, wantErr: true},
		"a proof above the followed depth": {spent: func(_, shallow block) *AccountNonceAt {
			return &AccountNonceAt{BlockID: shallow.ID, BlockPosition: shallow.Position, BlockHash: shallow.Hash,
				ReorgDepth: testReorgDepth, Nonce: 5}
		}, wantErr: true},
		"a proof that names no depth": {spent: func(deep, _ block) *AccountNonceAt {
			return &AccountNonceAt{BlockID: deep.ID, BlockPosition: deep.Position, BlockHash: deep.Hash, Nonce: 5}
		}, wantErr: true},
		"a proof below the followed depth": {spent: func(deep, _ block) *AccountNonceAt {
			return &AccountNonceAt{BlockID: deep.ID, BlockPosition: deep.Position, BlockHash: deep.Hash,
				ReorgDepth: testReorgDepth, Nonce: 5}
		}, wantNext: "6"},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := seedPreparationFixture(t)
			confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip)
			seedNonceCursor(t, fixture, 3)
			var deep, shallow block
			for position, target := range map[int64]*block{proofPosition: &deep, proofTip: &shallow} {
				if err := fixture.db.Raw(`SELECT id, position, block_hash FROM chain_blocks
					WHERE blockchain_id = ? AND position = ?`, fixture.blockchainID, position).Scan(target).Error; err != nil {
					t.Fatal(err)
				}
			}
			// Withdrawn answers that are not the one adopted on: of another address, at another block, of another count.
			for _, withdrawn := range []struct {
				address string
				at      block
				account int
			}{{storeDestination, deep, 5}, {fixture.signerAddress, shallow, 5}, {fixture.signerAddress, deep, 4}} {
				testutil.MustExec(t, fixture.db, `
					INSERT INTO evm_nonce_consumption_proofs (blockchain_id, address, nonce, block_id, block_position,
					    block_hash, account_nonce, provider, observed_by, followed_reorg_depth, retired_at)
					VALUES (?, ?, 3, ?, ?, ?, ?, 'test', 'test', ?, clock_timestamp())`, fixture.blockchainID,
					strings.ToLower(withdrawn.address), withdrawn.at.ID, withdrawn.at.Position, withdrawn.at.Hash,
					withdrawn.account, testReorgDepth)
			}
			withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
			fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
			lease := claimPreparationWithdrawal(t, fixture, withdrawalID, 2*time.Minute).Lease
			estimate := SignedAttemptEstimate{
				ObservedPendingNonce: 5, SpentThrough: tc.spent(deep, shallow), GasLimit: 21_000,
				LegacyGasPrice: big.NewInt(1_000_000_000), ProviderID: preparationProviderID,
			}
			var (
				prepared PreparedSignedAttempt
				err      error
			)
			testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				store, storeErr := NewStore(runtime)
				if storeErr != nil {
					t.Fatal(storeErr)
				}
				prepared, err = store.PrepareSignedAttempt(t.Context(), lease, testWallet(t, strings.Repeat("1", 64)),
					estimate)
			})
			var next string
			if scanErr := fixture.db.Raw(`SELECT next_nonce::text FROM evm_account_nonce_states
				WHERE blockchain_id = ? AND address = ?`, fixture.blockchainID, fixture.signerAddress).
				Scan(&next).Error; scanErr != nil {
				t.Fatal(scanErr)
			}
			if tc.wantErr {
				if !errors.Is(err, ErrNonceDrift) {
					t.Fatalf("prepared over an unproven pending nonce: %+v, %v; want %v", prepared, err, ErrNonceDrift)
				}
				if next != "3" || len(loadAddressProofs(t, fixture, 4)) != 0 {
					t.Fatalf("the refused preparation moved the cursor to %s or recorded a proof", next)
				}
				return
			}
			if err != nil || prepared.Nonce != 5 || next != tc.wantNext {
				t.Fatalf("prepared %+v (%v), cursor %s; want nonce 5 and cursor %s", prepared, err, next, tc.wantNext)
			}
			if proofs := loadAddressProofs(t, fixture, 4); len(proofs) != 1 || proofs[0] != "1/5/1" {
				t.Fatalf("the adoption recorded proofs %v, want nonce 4 spent at block 0 with depth 1", proofs)
			}
		})
	}
}

// A node whose estimate step lets the proof block fall out of the canonical chain after the gate read it.
type proofOrphaningNode struct {
	*fakeOutboundNode
	orphan func()
}

func (n *proofOrphaningNode) EstimateGas(ctx context.Context, call ethereum.CallMsg) (uint64, error) {
	if n.orphan != nil {
		n.orphan()
		n.orphan = nil
	}
	return n.fakeOutboundNode.EstimateGas(ctx, call)
}

// The gate's proof can stop holding before the lock reads it, its block orphaned or its answer withdrawn by another
// replica's lower reading; that refusal is back-pressure and spends no attempt.
func TestAProofThatStopsHoldingUnderTheLockSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		// Kept at the proof's block too, as a signed payout's own proof is.
		sibling bool
		stop    func(t *testing.T, fixture preparationFixture, hashes map[int64]common.Hash)
	}{
		"its block orphaned": {stop: func(t *testing.T, fixture preparationFixture, _ map[int64]common.Hash) {
			testutil.MustExec(t, fixture.db, `UPDATE chain_blocks SET status = 'orphaned'
				WHERE blockchain_id = ? AND position = ?`, fixture.blockchainID, proofTip)
		}},
		"its answer withdrawn":                           {stop: withdrawAnswers},
		"its answer withdrawn, kept about another nonce": {sibling: true, stop: withdrawAnswers},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := seedPreparationFixture(t)
			hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip)
			seedNonceCursor(t, fixture, 0)
			withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
			fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
			answering := &fakeOutboundNode{nonce: 2, gasPrice: big.NewInt(1_000_000_000),
				noncesAt: map[common.Hash]uint64{hashes[proofTip]: 2}}
			if tc.sibling {
				keepAnswer(t, fixture, hashes, "0", proofTip, 2)
			} else {
				// The gate keeps the answer at the confirmed tip.
				asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: answering}, func(worker *Worker) {
					cycle(t, worker, 1)
				})
			}
			// One more block sinks it, so the next claim adopts it; an honest node shows the nonce taken there too.
			extended := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip+1)
			answering.noncesAt[extended[proofTip+1]] = 2
			node := &proofOrphaningNode{fakeOutboundNode: answering, orphan: func() { tc.stop(t, fixture, extended) }}
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
				worker.retryDelay = time.Microsecond
				cycle(t, worker, 1)
			})
			var cursor string
			if err := fixture.db.Raw(`SELECT next_nonce::text FROM evm_account_nonce_states WHERE blockchain_id = ?`,
				fixture.blockchainID).Row().Scan(&cursor); err != nil {
				t.Fatal(err)
			}
			if state := payoutState(t, fixture, withdrawalID); node.orphan != nil || len(node.sent) != 0 || cursor != "0" ||
				state != "queued/0/rpc_estimate_failed/0/0" {
				t.Fatalf("the payout is %s after sends at %v, the cursor %s; want it requeued with its attempt refunded", state,
					sentNonces(t, answering), cursor)
			}
		})
	}
}

// Another replica's node answers 0 at the newest block.
func withdrawAnswers(t *testing.T, fixture preparationFixture, hashes map[int64]common.Hash) {
	t.Helper()
	id, hash := blockAt(t, fixture, hashes, proofTip+1)
	if err := RetireContradictedAnswers(fixture.db, fixture.blockchainID, fixture.signerAddress, AccountNonceAt{
		BlockID: id, BlockPosition: proofTip + 1, BlockHash: hash,
	}, "another-replica"); err != nil {
		t.Fatal(err)
	}
}

// A lane that signs only on evidence at or below its reference block takes no recorded answer from above it, however
// high: the sweep lane asks at its reference, the payout lane at no bound.
func TestARecordedNonceProofIsTakenOnlyAtOrBelowThePositionAsked(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, 4)
	for position, account := range map[int64]uint64{1: 2, 3: 3} {
		var block uuid.UUID
		if err := fixture.db.Raw(`SELECT id FROM chain_blocks WHERE blockchain_id = ? AND position = ?`,
			fixture.blockchainID, position).Row().Scan(&block); err != nil {
			t.Fatal(err)
		}
		if err := RecordNonceConsumption(fixture.db, ConsumedNonceCheck{
			BlockchainID: fixture.blockchainID, Address: fixture.signerAddress, Nonce: "1", BlockID: block,
			BlockPosition: position, BlockHash: strings.ToLower(hashes[position].Hex()), ReorgDepth: testReorgDepth,
		}, account, preparationProviderID, "proof-test"); err != nil {
			t.Fatal(err)
		}
	}
	for asked, want := range map[int64]string{4: "3 at 3", 2: "2 at 1", 0: "none"} {
		proof, _, err := RecordedNonceProof(fixture.db, fixture.blockchainID, fixture.signerAddress, 2, testReorgDepth,
			asked)
		got := "none"
		if proof != nil {
			got = fmt.Sprintf("%d at %d", proof.Nonce, proof.BlockPosition)
		}
		if err != nil || got != want {
			t.Fatalf("at or below %d the recorded answer is %s (%v), want %s", asked, got, err, want)
		}
	}
}

// A node without the confirmed block may answer the treasury's nonce there as 0 (ethrex does)
// rather than refuse. Below what the gateway's own landed payout had taken there it is no answer: the cursor path fails
// open, warned once and named, instead of reading it as "no outside transaction took the cursor's nonce".
func TestAnAnswerBelowTheGatewaysOwnLandedNoncesIsNoAnswer(t *testing.T) {
	fixture := seedPreparationFixture(t)
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip)
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	// 0 at every block: an answer while no payout of the gateway's has landed.
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)}
	logs := captureLaneLog(t)
	warned := func() int {
		return strings.Count(logs.String(), "the EVM treasury nonce at the confirmed block went unread")
	}
	// One worker throughout, as a process runs it.
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		cycle(t, worker, 1)
		if nonces := sentNonces(t, node); len(nonces) != 1 || nonces[0] != 0 || warned() != 0 {
			t.Fatalf("sent at %v and warned %d times, want the first payout at 0 unwarned", nonces, warned())
		}
		var first types.Transaction
		if err := first.UnmarshalBinary(node.sent[0]); err != nil {
			t.Fatal(err)
		}
		// Its bytes land at the confirmed tip, the chain confirms one more block, and a second payout waits.
		testutil.MustExec(t, fixture.db, `
			INSERT INTO chain_transactions (
				id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
				effective_policy_id, effective_policy_version, required_confirmation_count,
				current_confirmation_count, remaining_confirmation_count, progress_percent, required_position,
				confirmation_calculated_at, scanner_stale, created_at, updated_at)
			SELECT ?, block.blockchain_id, ?, block.id, block.position, block.block_hash, 'detected',
			       head.policy_id, head.policy_version, 1, 0, 1, 0, block.position, now(), false, now(), now()
			  FROM chain_blocks AS block
			  JOIN confirmation_policy_heads AS head ON head.blockchain_id = block.blockchain_id
			 WHERE block.blockchain_id = ? AND block.position = ? AND block.status = 'canonical'`,
			uuid.New(), strings.ToLower(first.Hash().Hex()), fixture.blockchainID, proofTip)
		confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip+1)
		createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
		node.nonce = 1
		cycle(t, worker, 2)
		named := fmt.Sprintf("blockchain_id=%s next_nonce=1 error=%q", fixture.blockchainID,
			(&BelowOwnNoncesError{Answer: 0, Own: 1}).Error())
		if warned() != 1 || !strings.Contains(logs.String(), named) {
			t.Fatalf("warned %d times over two ticks; logged %s; want one warning naming %s", warned(), logs.String(),
				named)
		}
		node.canonicalNonce = 1
		cycle(t, worker, 1)
	})
	if strings.Count(logs.String(), "the EVM treasury nonce at the confirmed block reads again") != 1 {
		t.Fatalf("logged %s; want the answer at the gateway's own nonces read as an answer again", logs.String())
	}
	// Only the gateway's own transactions in canonical blocks at or below the block read count; -1 is an answer.
	own := func(position int64, answer uint64) int64 {
		t.Helper()
		err := CheckOwnNonces(fixture.db, fixture.blockchainID, fixture.signerAddress, position, answer)
		var below *BelowOwnNoncesError
		if err == nil {
			return -1
		}
		if !errors.As(err, &below) {
			t.Fatal(err)
		}
		return int64(below.Own)
	}
	if own(proofTip-1, 0) != 0 || own(proofTip-1, 1) != -1 || own(proofTip, 0) != 1 || own(proofTip, 1) != -1 {
		t.Fatalf("the own nonces counted below the landing block, or not at it")
	}
	testutil.MustExec(t, fixture.db, `UPDATE chain_blocks SET status = 'orphaned' WHERE blockchain_id = ? AND position = ?`,
		fixture.blockchainID, proofTip)
	if own(proofTip+1, 0) != 0 {
		t.Fatalf("a payout whose block a rewind orphaned still counted as taken")
	}
}

// It runs on every payout tick while payouts wait and on every top-up preparation: a payout's intents are reached
// through its withdrawal, never by reading every intent or every landed transaction of the network.
func TestTheOwnNoncesCheckReachesPayoutIntentsThroughTheirWithdrawal(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	session, statements := testutil.CaptureSQL(db)
	if err := CheckOwnNonces(session, uuid.New(), "0x"+strings.Repeat("ab", 20), 1, 0); err != nil {
		t.Fatal(err)
	}
	if len(*statements) != 1 {
		t.Fatalf("the check ran %d statements, want 1", len(*statements))
	}
	nodes := testutil.PlanNodes(t, db, (*statements)[0])
	for _, node := range nodes {
		if node.NodeType == "Seq Scan" && node.RelationName == "signed_transaction_intents" {
			t.Errorf("the check reads every payout intent:\n%s", (*statements)[0])
		}
	}
	if !slices.ContainsFunc(nodes, func(node testutil.PlanNode) bool {
		return node.IndexName == "uq_signed_transaction_intents_withdrawal_generation"
	}) {
		t.Errorf("the check never reaches a payout's intents through its withdrawal: %+v", nodes)
	}
}
