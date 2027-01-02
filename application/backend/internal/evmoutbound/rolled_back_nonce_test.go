package evmoutbound

import (
	"cmp"
	"math/big"
	"os"
	"regexp"
	"slices"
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

// The scanner's rewind of every block above position, then the new branch up to tip: none of it holds a transaction of
// the treasury.
func rollBackAbove(t *testing.T, fixture preparationFixture, position, tip int64) {
	t.Helper()
	db := fixture.db
	testutil.WithTriggersDisabled(t, db, "chain_blocks", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE chain_blocks SET status = 'orphaned' WHERE blockchain_id = ? AND position > ?`,
			fixture.blockchainID, position)
		testutil.MustExec(t, tx, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, status, block_time)
			SELECT gen_random_uuid(), ?, at, '0x' || lpad(to_hex(at + 4096), 64, 'f'),
			       CASE WHEN at = ?::bigint + 1 THEN (SELECT block_hash FROM chain_blocks
			                WHERE blockchain_id = ? AND position = ? AND status = 'canonical')
			            ELSE '0x' || lpad(to_hex(at + 4095), 64, 'f') END, 'canonical', now()
			  FROM generate_series(?::bigint + 1, ?::bigint) AS at`, fixture.blockchainID, position,
			fixture.blockchainID, position, position, tip)
	})
	testutil.MustExec(t, db, `
		UPDATE chain_sync_checkpoints AS checkpoint
		   SET next_position = ? + 1, last_block_id = block.id, last_block_hash = block.block_hash,
		       updated_at = clock_timestamp()
		  FROM chain_blocks AS block
		 WHERE checkpoint.blockchain_id = ? AND checkpoint.stream = 'live:evm:canonical:v1'
		   AND block.blockchain_id = checkpoint.blockchain_id AND block.position = ? AND block.status = 'canonical'`,
		tip, fixture.blockchainID, tip)
}

// A node whose chain gives the treasury this next nonce, at a fee the fill may pay.
func treasuryNonceNode(signed *types.Transaction, next uint64) *fakeOutboundNode {
	node := evictionNode(signed)
	node.nonce, node.canonicalNonce = next, next
	node.header = &types.Header{Number: big.NewInt(1), BaseFee: big.NewInt(1)}
	return node
}

// What two ticks of the lane send, by nonce.
func laneSends(t *testing.T, fixture preparationFixture, node *fakeOutboundNode) []uint64 {
	t.Helper()
	node.sent = nil
	reconcilePayouts(t, fixture, node, 2)
	sent := sentNonces(t, node)
	slices.Sort(sent)
	return slices.Compact(sent)
}

// Whether the alert counts this payout (server/metrics.go fiatless_payouts_off_chain).
func countedOffChain(t *testing.T, fixture preparationFixture, payout uuid.UUID) (counted bool) {
	t.Helper()
	if err := fixture.db.Raw(`SELECT count(*) > 0 FROM blockchains AS network
		CROSS JOIN LATERAL `+outbound.TakenByReorg("blockchain_id = network.id", "moved")+`
		WHERE moved.id = ? AND (moved.status = 'confirmed' AND `+outbound.Unpaid("moved")+`
		   OR `+outbound.MayLandAgain("moved")+`)`, payout).Row().Scan(&counted); err != nil {
		t.Fatal(err)
	}
	return counted
}

// The first payout's nonce was proven taken, and it ended; the next one was sent above it.
type rolledBackProof struct {
	fixture preparationFixture
	first   PreparedSignedAttempt
	signed  *types.Transaction
	next    uuid.UUID
	// The last block the rollback leaves.
	kept int64
}

func (r *rolledBackProof) prove(t *testing.T, ticks int) {
	t.Helper()
	confirmPayoutChain(t, r.fixture.db, r.fixture.blockchainID, 1, testReorgDepth+1)
	reconcilePayouts(t, r.fixture, consumedNonceNode(r.signed), ticks)
	sinkProofs(t, r.fixture.db, r.fixture.blockchainID)
}

func (r *rolledBackProof) fail(t *testing.T) {
	t.Helper()
	if _, err := opstest.Fail(t, r.fixture.db, r.first.WithdrawalID); err != nil {
		t.Fatalf("premise: fail the payout on its nonce proof: %v", err)
	}
}

func (r *rolledBackProof) sendNext(t *testing.T) {
	t.Helper()
	r.next = createPreparationWithdrawal(t, r.fixture, r.fixture.tokenAssetID, "1.25")
	sendQueued(t, r.fixture, r.signed.Nonce()+1)
	if got := payoutState(t, r.fixture, r.next); got != "broadcast/1/-/1/2" {
		t.Fatalf("premise: the next payout is %s, want sent above the first one's nonce", got)
	}
}

func evictedProof(t *testing.T) *rolledBackProof {
	t.Helper()
	r := &rolledBackProof{}
	r.fixture, r.first, r.signed = evictedPayoutFixture(t)
	return r
}

func stuckProof(t *testing.T, state string) (*rolledBackProof, int) {
	t.Helper()
	stuck := stuckPayouts()[state](t)
	return &rolledBackProof{fixture: stuck.fixture, first: stuck.prepared,
		signed: reconciliationTestTransaction(t, stuck.prepared.SignedTransactionBytes())}, stuck.ticks
}

// Every way a payout ends on a nonce proof while no transaction of its own was linked to it.
func endedOnANonceProof() map[string]func(*testing.T) *rolledBackProof {
	return map[string]func(*testing.T) *rolledBackProof{
		"failed from broadcast": func(t *testing.T) *rolledBackProof {
			r := evictedProof(t)
			r.prove(t, 2)
			r.fail(t)
			return r
		},
		"failed from reconciliation": func(t *testing.T) *rolledBackProof {
			r, ticks := stuckProof(t, "in reconciliation")
			r.prove(t, ticks)
			r.fail(t)
			return r
		},
		"failed once escalated": func(t *testing.T) *rolledBackProof {
			r, ticks := stuckProof(t, "escalated")
			r.prove(t, ticks)
			r.fail(t)
			return r
		},
		"seen in a block a reorg took, then failed": func(t *testing.T) *rolledBackProof {
			r := evictedProof(t)
			landWithdrawalTransaction(t, r.fixture.db, r.fixture.blockchainID, r.first.TxHash, "detected")
			reorgOutPayout(t, r.fixture.db, r.fixture.blockchainID, r.first.TxHash)
			r.prove(t, 2)
			r.fail(t)
			return r
		},
		// The person's own payment is in block 1, below the transaction that took the nonce, and stays.
		"paid by another transaction": func(t *testing.T) *rolledBackProof {
			r := evictedProof(t)
			r.kept = 1
			confirmPayoutChain(t, r.fixture.db, r.fixture.blockchainID, 1, 0)
			testutil.RecordPaymentByHand(t, r.fixture.db, r.first.WithdrawalID, "0x"+strings.Repeat("ab", 32), 1, 21_000, 0)
			r.prove(t, 2)
			if _, err := opstest.PaidBy(t, r.fixture.db, r.first.WithdrawalID, "0x"+strings.Repeat("ab", 32)); err != nil {
				t.Fatalf("premise: confirm the payout on the payment by hand: %v", err)
			}
			return r
		},
	}
}

// A rollback takes the transaction that held an ended payout's nonce: the nonce is empty again, the lane sends nothing
// at it, and the payout above waits. The page offers the nonce, and the lane fills it.
func TestANonceARollbackEmptiedUnderAnEndedPayoutIsFilled(t *testing.T) {
	t.Parallel()
	states := endedOnANonceProof()
	states["gas top-up failed from broadcast"] = func(t *testing.T) *rolledBackProof {
		r := evictedProof(t)
		r.prove(t, 2)
		testutil.WithTriggersDisabled(t, r.fixture.db, "withdrawals", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `UPDATE withdrawals SET kind = 'gas_top_up', external_id = NULL, new_destination = NULL
				WHERE id = ?`, r.first.WithdrawalID)
		})
		testutil.MustExec(t, r.fixture.db, `UPDATE outbox_events SET payload = payload || '{"fixture": true}'
			WHERE aggregate_type = 'withdrawal' AND aggregate_id = ?`, r.first.WithdrawalID.String())
		r.fail(t)
		return r
	}
	for name, drive := range states {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := drive(t)
			r.sendNext(t)
			rollBackAbove(t, r.fixture, r.kept, 9)
			node := treasuryNonceNode(r.signed, r.signed.Nonce())
			if sent := laneSends(t, r.fixture, node); !slices.Equal(sent, []uint64{8}) {
				t.Fatalf("premise: the lane sends %v, want only the payout above the empty nonce", sent)
			}
			if _, err := opstest.FillNonceGap(t, r.fixture.db, r.next, r.signed.Nonce()); err != nil {
				t.Errorf("nonce 7 is empty and the payout at 8 waits on it; Fill empty nonce answers %v", err)
			}
			if sent := laneSends(t, r.fixture, node); !slices.Equal(sent, []uint64{7, 8}) {
				t.Errorf("the lane sends %v, want the fill of nonce 7 and the payout at 8", sent)
			}
			requireWaitingNonce(t, r.fixture.db, r.next, nil, "8 above none 7 signed")
		})
	}
}

// The same rollback makes the ended payout's public bytes valid again: the alert counts it until its nonce is taken.
func TestAnEndedPayoutWhoseNonceARollbackEmptiedIsCounted(t *testing.T) {
	t.Parallel()
	for name, drive := range endedOnANonceProof() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := drive(t)
			if countedOffChain(t, r.fixture, r.first.WithdrawalID) {
				t.Fatal("premise: counted while another transaction holds its nonce")
			}
			rollBackAbove(t, r.fixture, r.kept, 9)
			if !countedOffChain(t, r.fixture, r.first.WithdrawalID) {
				t.Error("the ended payout's bytes may land again, and nothing counts it")
			}
			if listed := offChainByTheRunbook(t, r.fixture); !slices.Equal(listed, []uuid.UUID{r.first.WithdrawalID}) {
				t.Errorf("the runbook lists %v, want the ended payout alone", listed)
			}
		})
	}
}

// A fill that ended is off the chain again, and its nonce is empty below the payout that waits.
func TestAFillARollbackTookIsFilledAgain(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		sunk bool
		want string
	}{"landed, its proof not sunk": {false, "signed"}, "filled": {true, "filled"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture, prepared, signed := evictedPayoutFixture(t)
			fill := landedFill(t, fixture, signed, prepared.WithdrawalID, 6, tc.sunk)
			if fill.Status != tc.want {
				t.Fatalf("premise: the fill is %+v, want %s", fill, tc.want)
			}
			rollBackAbove(t, fixture, 0, 9)
			node := treasuryNonceNode(signed, 6)
			if sent := laneSends(t, fixture, node); slices.Contains(sent, 6) {
				return
			}
			if _, err := opstest.FillNonceGap(t, fixture.db, prepared.WithdrawalID, 6); err != nil {
				t.Fatalf("nonce 6 is empty and the payout at 7 waits on it; the lane does not send the fill again, and "+
					"Fill empty nonce answers %v", err)
			}
			if sent := laneSends(t, fixture, node); !slices.Contains(sent, 6) {
				t.Fatalf("the lane sends %v, want a fill of nonce 6", sent)
			}
		})
	}
}

// A fill of nonce below waiting, asked for, signed and landed; its proof then sinks below the followed depth or not.
func landedFill(
	t *testing.T, fixture preparationFixture, signed *types.Transaction, waiting uuid.UUID, nonce uint64, sunk bool,
) gapFill {
	t.Helper()
	requested, err := opstest.FillNonceGap(t, fixture.db, waiting, nonce)
	if err != nil {
		t.Fatalf("premise: ask for the fill of nonce %d: %v", nonce, err)
	}
	node := treasuryNonceNode(signed, nonce)
	reconcilePayouts(t, fixture, node, 1)
	var tip int64
	if err := fixture.db.Raw(`SELECT next_position - 1 FROM chain_sync_checkpoints
		WHERE blockchain_id = ? AND stream = 'live:evm:canonical:v1'`, fixture.blockchainID).Row().Scan(&tip); err != nil {
		t.Fatal(err)
	}
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, tip+proofTip)
	node.nonce, node.canonicalNonce = nonce+1, nonce+1
	reconcilePayouts(t, fixture, node, 1)
	if sunk {
		sinkProofs(t, fixture.db, fixture.blockchainID)
		reconcilePayouts(t, fixture, node, 1)
	}
	return loadGapFill(t, fixture.db, requested.ID)
}

// The fill took the nonce of a payout a person failed; a rollback takes the fill, so the failed payout's bytes may land
// again, and only a new fill stops them.
func TestAFillAtAFailedPayoutsNonceIsFilledAgainAfterARollback(t *testing.T) {
	t.Parallel()
	r := evictedProof(t)
	landWithdrawalTransaction(t, r.fixture.db, r.fixture.blockchainID, r.first.TxHash, "detected")
	linkPayout(t, r.fixture)
	reorgOutPayout(t, r.fixture.db, r.fixture.blockchainID, r.first.TxHash)
	r.prove(t, 2)
	r.fail(t)
	r.sendNext(t)
	// First rollback: the transaction that held nonce 7 is gone, and the fill takes it.
	rollBackAbove(t, r.fixture, 0, 9)
	if !countedOffChain(t, r.fixture, r.first.WithdrawalID) {
		t.Fatal("premise: a failed payout that was linked to its transaction is counted")
	}
	if fill := landedFill(t, r.fixture, r.signed, r.next, 7, true); fill.Status != "filled" {
		t.Fatalf("premise: the fill is %+v, want filled", fill)
	}
	if countedOffChain(t, r.fixture, r.first.WithdrawalID) {
		t.Error("the fill holds the failed payout's nonce, and it is still counted as able to land")
	}
	// Second rollback: the fill is gone.
	testutil.WithTriggersDisabled(t, r.fixture.db, "chain_blocks", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE chain_blocks SET status = 'orphaned' WHERE blockchain_id = ? AND position > 9`,
			r.fixture.blockchainID)
	})
	if !countedOffChain(t, r.fixture, r.first.WithdrawalID) {
		t.Fatal("premise: the failed payout's bytes may land again, and the alert counts it")
	}
	node := treasuryNonceNode(r.signed, 7)
	if sent := laneSends(t, r.fixture, node); slices.Contains(sent, 7) {
		return
	}
	if _, err := opstest.FillNonceGap(t, r.fixture.db, r.next, 7); err != nil {
		t.Fatalf("nonce 7 is empty, the failed payout's bytes may land at it; Fill empty nonce answers %v", err)
	}
}

// One rollback takes both the transaction that held a failed payout's nonce 7 and the fill of nonce 8 below the payout
// at 9: both nonces are filled, the lowest first.
func TestARollbackThatTookTheProofAndAFillIsFilledFromTheLowestNonce(t *testing.T) {
	t.Parallel()
	r := evictedProof(t)
	r.prove(t, 2)
	r.fail(t)
	r.next = createPreparationWithdrawal(t, r.fixture, r.fixture.tokenAssetID, "1.25")
	sendQueued(t, r.fixture, 9)
	requireWaitingNonce(t, r.fixture.db, r.next, nil, "9 above 8")
	if fill := landedFill(t, r.fixture, r.signed, r.next, 8, true); fill.Status != "filled" {
		t.Fatalf("premise: the fill is %+v, want filled", fill)
	}
	rollBackAbove(t, r.fixture, 0, 9)
	node := treasuryNonceNode(r.signed, 7)
	for _, nonce := range []uint64{7, 8} {
		node.nonce, node.canonicalNonce = nonce, nonce
		if sent := laneSends(t, r.fixture, node); slices.Contains(sent, nonce) {
			continue
		}
		if _, err := opstest.FillNonceGap(t, r.fixture.db, r.next, nonce); err != nil {
			t.Errorf("nonce %d is empty below the payout at 9; Fill empty nonce answers %v", nonce, err)
			continue
		}
		if sent := laneSends(t, r.fixture, node); !slices.Contains(sent, nonce) {
			t.Errorf("the lane sends %v, want a fill of nonce %d", sent, nonce)
		}
	}
}

// The transaction that held the nonce lands again after the rollback: the failed payout can land no more, and the alert
// lets it go. "confirming": the door ended its allocation as replaced; "confirmed": it stayed confirmed.
func TestAFailedPayoutsNonceTakenAgainAfterARollbackIsNoLongerCounted(t *testing.T) {
	t.Parallel()
	for name, drive := range map[string]func(*testing.T) *rolledBackProof{
		"failed from confirming": func(t *testing.T) *rolledBackProof {
			r := evictedProof(t)
			landWithdrawalTransaction(t, r.fixture.db, r.fixture.blockchainID, r.first.TxHash, "detected")
			linkPayout(t, r.fixture)
			reorgOutPayout(t, r.fixture.db, r.fixture.blockchainID, r.first.TxHash)
			r.prove(t, 2)
			return r
		},
		"failed from confirmed": func(t *testing.T) *rolledBackProof {
			r := &rolledBackProof{}
			r.fixture, r.first, r.signed, _ = settledPayoutReorgedOut(t, true)
			r.prove(t, 1)
			return r
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := drive(t)
			r.fail(t)
			rollBackAbove(t, r.fixture, 0, 9)
			if !countedOffChain(t, r.fixture, r.first.WithdrawalID) {
				t.Fatal("premise: the failed payout's bytes may land again, and it is counted")
			}
			reconcilePayouts(t, r.fixture, consumedNonceNode(r.signed), 3)
			sinkProofs(t, r.fixture.db, r.fixture.blockchainID)
			reconcilePayouts(t, r.fixture, consumedNonceNode(r.signed), 3)
			if countedOffChain(t, r.fixture, r.first.WithdrawalID) {
				t.Error("another transaction holds its nonce again, below every followed reorg, and it is still counted")
			}
		})
	}
}

// An ended payout's lost proof is made once more: once another transaction is proven to hold the nonce again, no later
// block asks the node about it.
func TestAProofMadeAgainAfterARollbackIsNotReadForEver(t *testing.T) {
	t.Parallel()
	r := evictedProof(t)
	r.prove(t, 2)
	r.fail(t)
	rollBackAbove(t, r.fixture, 0, testReorgDepth+1)
	node := consumedNonceNode(r.signed)
	reconcilePayouts(t, r.fixture, node, 2)
	if len(node.nonceReads) != 1 {
		t.Fatalf("the node was asked for the nonce %d times after the rollback, want once", len(node.nonceReads))
	}
	for block := int64(2); block < 6; block++ {
		confirmPayoutChain(t, r.fixture.db, r.fixture.blockchainID, 1, testReorgDepth+block)
		reconcilePayouts(t, r.fixture, node, 1)
	}
	if len(node.nonceReads) != 1 {
		t.Errorf("four later blocks asked the node %d times more, want none", len(node.nonceReads)-1)
	}
}

// A payout is confirmed on a payment by hand, and a reorg takes that payment and the proof of the payout's nonce. The
// nonce is asked for at each newer block until the payment is in a block again, and no more after that.
func TestANonceIsReadAtEachBlockOnlyWhileAReorgTookThePayment(t *testing.T) {
	t.Parallel()
	r := evictedProof(t)
	fixture, db, payout := r.fixture, r.fixture.db, r.first.WithdrawalID
	confirmPayoutChain(t, db, fixture.blockchainID, 1, 0)
	hash := payByHandAt(t, r, payout, fixture.signerAddress, r.signed.Nonce()+1, 1)
	r.prove(t, 2)
	if _, err := opstest.PaidBy(t, db, payout, hash); err != nil {
		t.Fatalf("premise: confirm the payout on the payment by hand: %v", err)
	}
	reorgOutPayout(t, db, fixture.blockchainID, hash)
	rollBackAbove(t, fixture, 0, 9)
	node := treasuryNonceNode(r.signed, r.signed.Nonce()+2)
	readOver := func(blocks int64) int {
		t.Helper()
		before := len(node.nonceReads)
		for range blocks {
			var tip int64
			if err := db.Raw(`SELECT next_position FROM chain_sync_checkpoints WHERE blockchain_id = ?
				AND stream = 'live:evm:canonical:v1'`, fixture.blockchainID).Row().Scan(&tip); err != nil {
				t.Fatal(err)
			}
			confirmPayoutChain(t, db, fixture.blockchainID, 1, tip)
			reconcilePayouts(t, fixture, node, 1)
		}
		return len(node.nonceReads) - before
	}
	if read := readOver(4); read != 4 {
		t.Fatalf("premise: the node was asked %d times in four blocks while the payment was off the chain, want 4", read)
	}
	var paying uuid.UUID
	if err := db.Raw(`SELECT id FROM chain_transactions WHERE tx_hash = ?`, hash).Row().Scan(&paying); err != nil {
		t.Fatal(err)
	}
	landInBlock(t, db, paying, 9, true)
	if read := readOver(4); read != 0 {
		t.Errorf("the node was asked %d times in four blocks after the payment was back, want none", read)
	}
}

// A newer, lower answer withdrew the proof a payout was failed on, so its repeat waits. Another transaction takes the
// nonce after all: the proof is made again, and the repeat is sent.
func TestARetiredNonceProofIsMadeAgainAndFreesTheRepeat(t *testing.T) {
	t.Parallel()
	r := evictedProof(t)
	r.prove(t, 2)
	r.fail(t)
	testutil.MustExec(t, r.fixture.db, `UPDATE evm_nonce_consumption_proofs SET retired_at = clock_timestamp()
		WHERE blockchain_id = ? AND retired_at IS NULL`, r.fixture.blockchainID)
	repeat := createPreparationWithdrawal(t, r.fixture, r.fixture.tokenAssetID, "1.25")
	requireRepeatWaits(t, r.fixture, repeat, "its proof is withdrawn")
	confirmPayoutChain(t, r.fixture.db, r.fixture.blockchainID, 1, testReorgDepth+8)
	reconcilePayouts(t, r.fixture, consumedNonceNode(r.signed), 4)
	sinkProofs(t, r.fixture.db, r.fixture.blockchainID)
	requireClaims(t, r.fixture, repeat)
}

// Lands a payment by hand for the payout, as the scanner records it: from sender, at this nonce.
func payByHandAt(t *testing.T, r *rolledBackProof, payout uuid.UUID, sender string, nonce uint64, position int64) string {
	t.Helper()
	hash := "0x" + strings.Repeat("ab", 32)
	testutil.RecordPaymentByHand(t, r.fixture.db, payout, hash, position, 21_000, 0)
	testutil.MustExec(t, r.fixture.db, `UPDATE chain_transactions
		   SET sender_address = ?, metadata = jsonb_build_object('nonce', ?::numeric) WHERE tx_hash = ?`, sender, nonce, hash)
	return hash
}

// A reorg takes a payment by hand and the proof the payout ended on. At the payout's nonce a fill would cancel the
// payment; at another one, or from another sender, the fill stops the payout's own bytes, which could pay twice.
func TestAFillTakesNoNonceOfAPaymentAReorgTook(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		sender string
		nonce  uint64
		filled bool
	}{
		"at the payout's nonce": {nonce: 7},
		"at another nonce":      {nonce: 9, filled: true},
		"from another sender":   {sender: "0x" + strings.Repeat("e", 40), nonce: 7, filled: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := evictedProof(t)
			confirmPayoutChain(t, r.fixture.db, r.fixture.blockchainID, 1, 0)
			hash := payByHandAt(t, r, r.first.WithdrawalID, cmp.Or(tc.sender, r.fixture.signerAddress), tc.nonce, 1)
			r.prove(t, 2)
			if _, err := opstest.PaidBy(t, r.fixture.db, r.first.WithdrawalID, hash); err != nil {
				t.Fatalf("premise: confirm the payout on the payment by hand: %v", err)
			}
			r.sendNext(t)
			reorgOutPayout(t, r.fixture.db, r.fixture.blockchainID, hash)
			rollBackAbove(t, r.fixture, 0, 9)
			_, err := opstest.FillNonceGap(t, r.fixture.db, r.next, 7)
			want := []uint64{8}
			if tc.filled {
				want = []uint64{7, 8}
				if err != nil {
					t.Errorf("the payment does not need nonce 7; Fill empty nonce answers %v", err)
				}
			} else {
				opstest.RequireRefusal(t, err, ops.GapFillPaymentReorged, "the fill")
				testutil.RequireRefusal(t, fillPastTheDoor(t, r.fixture, r.next, 7), "23514",
					"a nonce gap fill never takes the nonce of a payment a reorg took", "a fill written past the door")
			}
			if sent := laneSends(t, r.fixture, treasuryNonceNode(r.signed, 7)); !slices.Equal(sent, want) {
				t.Errorf("the lane sends %v, want %v", sent, want)
			}
		})
	}
}

// The payment used nonce 8, above the payout's own 7. Once the payout's own bytes land and pay, the payment would pay a
// second time, and the fill takes its nonce; not while those bytes failed there, or a reorg took them too.
func TestAFillTakesThePaymentsNonceOnceThePayoutsOwnBytesPaid(t *testing.T) {
	t.Parallel()
	for name, own := range map[string]struct {
		state     string
		succeeded bool
		filled    bool
	}{
		"paid":                 {"detected", true, true},
		"failed there":         {"detected", false, false},
		"taken by a reorg too": {"reverted", true, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := evictedProof(t)
			confirmPayoutChain(t, r.fixture.db, r.fixture.blockchainID, 1, 0)
			hash := payByHandAt(t, r, r.first.WithdrawalID, r.fixture.signerAddress, 8, 1)
			r.prove(t, 2)
			if _, err := opstest.PaidBy(t, r.fixture.db, r.first.WithdrawalID, hash); err != nil {
				t.Fatalf("premise: confirm the payout on the payment by hand: %v", err)
			}
			r.next = createPreparationWithdrawal(t, r.fixture, r.fixture.tokenAssetID, "1.25")
			sendQueued(t, r.fixture, 9)
			reorgOutPayout(t, r.fixture.db, r.fixture.blockchainID, hash)
			rollBackAbove(t, r.fixture, 0, 9)
			_, err := opstest.FillNonceGap(t, r.fixture.db, r.next, 8)
			opstest.RequireRefusal(t, err, ops.GapFillPaymentReorged, "the fill while the payment is the only one")
			landWithdrawalTransaction(t, r.fixture.db, r.fixture.blockchainID, r.first.TxHash, own.state)
			testutil.MustExec(t, r.fixture.db, `UPDATE chain_transactions SET succeeded = ? WHERE tx_hash = ?`,
				own.succeeded, r.first.TxHash)
			_, err = opstest.FillNonceGap(t, r.fixture.db, r.next, 8)
			want := []uint64{9}
			if own.filled {
				want = []uint64{8, 9}
				if err != nil {
					t.Errorf("the payout's own bytes paid, and the payment at 8 would pay again; the fill answers %v", err)
				}
			} else {
				opstest.RequireRefusal(t, err, ops.GapFillPaymentReorged, "the fill")
			}
			if sent := laneSends(t, r.fixture, treasuryNonceNode(r.signed, 8)); !slices.Equal(sent, want) {
				t.Errorf("the lane sends %v, want %v", sent, want)
			}
			// Beside it the runbook says what an unpaid customer needs.
			if listed := offChainByTheRunbook(t, r.fixture); slices.Contains(listed, r.first.WithdrawalID) == own.filled {
				t.Errorf("the runbook lists %v, the payout paid: %v", listed, own.filled)
			}
			if counted := countedOffChain(t, r.fixture, r.first.WithdrawalID); counted == own.filled {
				t.Errorf("the alert counts the payout: %v, and it was paid: %v", counted, own.filled)
			}
		})
	}
}

// Another transaction takes the nonce of a payment a reorg took. The payout ends as not paid once that one is below every
// followed reorg, nothing the payout signed can land either, and the treasury sent the payment: what another address
// sent may come back under another nonce. taken is the last nonce the new branch holds.
func TestAPayoutEndsAsNotPaidOnceThePaymentAReorgTookIsDead(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		sender       string
		nonce, taken uint64
		unsigned     bool // the payout signed nothing
		unknown      bool // the scanner stored no nonce for the payment
		ends         bool
	}{
		"at the payout's nonce":                 {nonce: 7, taken: 7, ends: true},
		"at a later nonce":                      {nonce: 8, taken: 8, ends: true},
		"at an earlier nonce":                   {nonce: 6, taken: 7, ends: true},
		"of a payout that signed nothing":       {nonce: 8, taken: 8, unsigned: true, ends: true},
		"not while its nonce is free":           {nonce: 8, taken: 7},
		"not while the payout's own may land":   {nonce: 6, taken: 6},
		"not one that another address had sent": {sender: "0x" + strings.Repeat("e", 40), nonce: 7, taken: 7},
		"not at a nonce nobody stored":          {nonce: 8, taken: 8, unknown: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := evictedProof(t)
			db, payout := r.fixture.db, r.first.WithdrawalID
			confirmPayoutChain(t, db, r.fixture.blockchainID, 1, 0)
			if tc.unsigned {
				payout = createPreparationWithdrawal(t, r.fixture, r.fixture.tokenAssetID, "1.5")
			}
			hash := payByHandAt(t, r, payout, cmp.Or(tc.sender, r.fixture.signerAddress), tc.nonce, 1)
			if tc.unknown {
				testutil.MustExec(t, db, `UPDATE chain_transactions SET metadata = '{}' WHERE tx_hash = ?`, hash)
			}
			r.prove(t, 2)
			if _, err := opstest.PaidBy(t, db, payout, hash); err != nil {
				t.Fatalf("premise: confirm the payout on the payment by hand: %v", err)
			}
			// A counted treasury names the payment; the person who ends the payout is not asked about it.
			testutil.TreasuryWallet(t, db, r.fixture.blockchainID)
			var paying uuid.UUID
			if err := db.Raw(`SELECT id FROM chain_transactions WHERE tx_hash = ?`, hash).Row().Scan(&paying); err != nil {
				t.Fatal(err)
			}
			testutil.NameOutflow(t, db, payout, paying)
			_, err := opstest.Fail(t, db, payout)
			opstest.RequireRefusal(t, err, ops.FailPayoutStands, "while the payment stands")
			reorgOutPayout(t, db, r.fixture.blockchainID, hash)
			rollBackAbove(t, r.fixture, 0, 9)
			byHand := func() error {
				return db.Exec(`UPDATE withdrawals SET status = 'failed', failure_code = 'failed_by_operator',
					failure_message = 'by hand', completed_at = clock_timestamp(), updated_at = clock_timestamp()
					WHERE id = ?`, payout).Error
			}
			refused := func(when string) {
				t.Helper()
				_, err := opstest.Fail(t, db, payout)
				opstest.RequireRefusal(t, err, ops.FailPayoutPaymentReorged, when)
				testutil.RequireRefusal(t, byHand(), "55000", "terminal withdrawal is immutable", "by hand "+when)
			}
			refused("while nothing took a nonce")
			reconcilePayouts(t, r.fixture, treasuryNonceNode(r.signed, tc.taken+1), 2)
			refused("while a followed reorg can take what took it")
			sinkProofs(t, db, r.fixture.blockchainID)
			if !tc.ends {
				refused("once the proof has sunk")
				return
			}
			// The node had answered too high: a newer block shows one of the two nonces free.
			reconcilePayouts(t, r.fixture, treasuryNonceNode(r.signed, max(tc.nonce, 7)), 2)
			refused("once a newer block shows a nonce free")
			reconcilePayouts(t, r.fixture, treasuryNonceNode(r.signed, tc.taken+1), 2)
			sinkProofs(t, db, r.fixture.blockchainID)
			if failed, err := opstest.Fail(t, db, payout); err != nil || failed.Status != "failed" {
				t.Fatalf("It was not paid answers %+v, %v; want the payout failed", failed, err)
			}
			if countedOffChain(t, r.fixture, payout) || slices.Contains(offChainByTheRunbook(t, r.fixture), payout) {
				t.Error("the payout ended, and it is still counted or listed as off the chain")
			}
		})
	}
}

// A counted treasury names the payment a reorg took, and the merchant asks for the same debt again. Send anyway waits
// until another transaction holds the payment's nonce below every followed reorg; and again once a deeper reorg takes
// that proof, when the payout the payment had paid has failed.
func TestSendAnywayWaitsWhileThePaymentAReorgTookMayLand(t *testing.T) {
	t.Parallel()
	r := evictedProof(t)
	fixture, db, payout := r.fixture, r.fixture.db, r.first.WithdrawalID
	confirmPayoutChain(t, db, fixture.blockchainID, 1, 0)
	hash := payByHandAt(t, r, payout, fixture.signerAddress, 8, 1)
	r.prove(t, 2)
	if _, err := opstest.PaidBy(t, db, payout, hash); err != nil {
		t.Fatalf("premise: confirm the payout on the payment by hand: %v", err)
	}
	testutil.TreasuryWallet(t, db, fixture.blockchainID)
	var paying uuid.UUID
	if err := db.Raw(`SELECT id FROM chain_transactions WHERE tx_hash = ?`, hash).Row().Scan(&paying); err != nil {
		t.Fatal(err)
	}
	testutil.NameOutflow(t, db, payout, paying)
	reorgOutPayout(t, db, fixture.blockchainID, hash)
	rollBackAbove(t, fixture, 0, 9)
	repeat := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	sendAnyway := func() error {
		_, err := ops.ReleaseRepeatedPayout(t.Context(), db, releaseDoor(t, db, repeat, "another debt"))
		return err
	}
	// Another transaction holds the payout's own nonce 7; the payment's 8 is free.
	reconcilePayouts(t, fixture, treasuryNonceNode(r.signed, 8), 2)
	sinkProofs(t, db, fixture.blockchainID)
	opstest.RequireRefusal(t, sendAnyway(), ops.RepeatedPayoutEarlierMayLand, "Send anyway while the payment's nonce is free")
	requireRepeatWaits(t, fixture, repeat, "the payment's nonce is free")
	landInBlock(t, db, paying, 9, true)
	opstest.RequireRefusal(t, sendAnyway(), ops.RepeatedPayoutEarlierMayLand, "Send anyway while the payment is back and not confirmed")
	testutil.MustExec(t, db, `UPDATE chain_transactions SET state = 'reverted', reverted_at = clock_timestamp(),
		inclusion_block_id = NULL, inclusion_position = NULL, inclusion_block_hash = NULL WHERE id = ?`, paying)
	reconcilePayouts(t, fixture, treasuryNonceNode(r.signed, 9), 2)
	sinkProofs(t, db, fixture.blockchainID)
	if _, err := opstest.Fail(t, db, payout); err != nil {
		t.Fatalf("premise: end the payout once both nonces are taken: %v", err)
	}
	testutil.MustExec(t, db, `UPDATE evm_nonce_consumption_proofs SET retired_at = clock_timestamp()
		WHERE blockchain_id = ? AND retired_at IS NULL`, fixture.blockchainID)
	opstest.RequireRefusal(t, sendAnyway(), ops.RepeatedPayoutEarlierMayLand, "Send anyway once a deeper reorg took the proof")
	sinkProofs(t, db, fixture.blockchainID)
	reconcilePayouts(t, fixture, treasuryNonceNode(r.signed, 9), 4)
	sinkProofs(t, db, fixture.blockchainID)
	if err := sendAnyway(); err != nil {
		t.Fatalf("Send anyway once another transaction holds the payment's nonce again: %v", err)
	}
	requireClaims(t, fixture, repeat)
}

// The payment by hand holds the nonce below the payout's own. A reorg takes it, and it lands again and fails: it pays
// nothing, and what the payout signed still may. The repeat of the debt waits, also while the payout's own is in a block
// and not confirmed, and nobody sends it. It goes by itself once another transaction holds the payout's nonce. The same
// when the payment succeeds and pays somebody else alone, as a batch may. Had it paid that payout again, it would answer
// for it, whatever else it skipped, and the repeat would be another debt. On a treasury nobody
// counted only the failure names the payment: a second reorg that takes it frees nothing, and once it is dead nothing waits.
func TestARepeatWaitsWhileThePaymentFailedAndThePayoutsOwnMayLand(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ paid, skipped, inBlock, uncounted bool }{
		"its own is in no block": {}, "its own is in a block": {inBlock: true}, "the payment paid again": {paid: true},
		"the payment paid somebody else alone": {skipped: true}, "nobody counted the treasury": {uncounted: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := evictedProof(t)
			fixture, db, payout := r.fixture, r.fixture.db, r.first.WithdrawalID
			confirmPayoutChain(t, db, fixture.blockchainID, 1, 0)
			hash := payByHandAt(t, r, payout, fixture.signerAddress, r.signed.Nonce()-1, 1)
			r.prove(t, 2)
			if _, err := opstest.PaidBy(t, db, payout, hash); err != nil {
				t.Fatalf("premise: confirm the payout on the payment by hand: %v", err)
			}
			testutil.TreasuryWallet(t, db, fixture.blockchainID)
			var paying uuid.UUID
			if err := db.Raw(`SELECT id FROM chain_transactions WHERE tx_hash = ?`, hash).Row().Scan(&paying); err != nil {
				t.Fatal(err)
			}
			if !tc.uncounted {
				testutil.NameOutflow(t, db, payout, paying)
			}
			reorgOutPayout(t, db, fixture.blockchainID, hash)
			rollBackAbove(t, fixture, 0, 9)
			repeat := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
			if !tc.uncounted {
				requireRepeatWaits(t, fixture, repeat, "a reorg took the payment")
			}
			landInBlock(t, db, paying, 9, tc.paid || tc.skipped)
			if tc.paid {
				transferAgain(t, db, paying, "")
				testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
					testutil.MustExec(t, tx, `INSERT INTO withdrawals SELECT (jsonb_populate_record(one, jsonb_build_object(
						'id', gen_random_uuid(), 'external_id', 'skipped', 'amount', 2))).* FROM withdrawals AS one WHERE id = ?`, payout)
				})
			}
			if tc.skipped {
				transferAgain(t, db, paying, "0x000000000000000000000000000000000000dead")
			}
			testutil.MustExec(t, db, `UPDATE chain_transactions SET state = 'confirmed', confirmed_at = now(),
				current_confirmation_count = required_confirmation_count, remaining_confirmation_count = 0, progress_percent = 100
				WHERE id = ?`, paying)
			if tc.paid {
				requireClaims(t, fixture, repeat)
				return
			}
			if !tc.skipped {
				testutil.MustExec(t, db, `INSERT INTO treasury_incidents (
					blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind)
					SELECT blockchain_id, chain_transaction_id, (SELECT id FROM wallets ORDER BY derivation_index LIMIT 1),
					       chain_asset_id, amount, 'confirmed_payout_failed' FROM withdrawals WHERE id = ?`, payout)
			}
			if tc.inBlock {
				own := testutil.RecordPaymentByHand(t, db, payout, r.first.TxHash, 10, 21_000, 0)
				testutil.WithTriggersDisabled(t, db, "chain_transactions", func(tx *gorm.DB) {
					testutil.MustExec(t, tx, `UPDATE chain_transactions SET state = 'detected', confirmed_at = NULL,
						current_confirmation_count = 0, remaining_confirmation_count = required_confirmation_count, progress_percent = 0
						WHERE id = ?`, own)
				})
			}
			requireRepeatWaits(t, fixture, repeat, "the payment did not pay and the payout's own may")
			_, err := ops.ReleaseRepeatedPayout(t.Context(), db, releaseDoor(t, db, repeat, "another debt"))
			opstest.RequireRefusal(t, err, ops.RepeatedPayoutEarlierMayLand, "Send anyway while the payout's own may pay")
			if !strings.Contains(err.Error(), r.first.TxHash) || strings.Contains(err.Error(), hash) {
				t.Errorf("Send anyway answers %q, want it to name the payout's own %s, not the payment", err, r.first.TxHash)
			}
			if tc.inBlock {
				return
			}
			if tc.uncounted {
				testutil.MustExec(t, db, `UPDATE chain_transactions SET state = 'reverted', reverted_at = clock_timestamp(),
					confirmed_at = NULL, current_confirmation_count = 0, remaining_confirmation_count = required_confirmation_count,
					progress_percent = 0, inclusion_block_id = NULL, inclusion_position = NULL, inclusion_block_hash = NULL
					WHERE id = ?`, paying)
				requireRepeatWaits(t, fixture, repeat, "a second reorg took the failed payment")
			}
			reconcilePayouts(t, fixture, treasuryNonceNode(r.signed, r.signed.Nonce()+1), 2)
			requireRepeatWaits(t, fixture, repeat, "a followed reorg can take what took the payout's nonce")
			sinkProofs(t, db, fixture.blockchainID)
			requireClaims(t, fixture, repeat)
		})
	}
}

// One payment by hand for two payouts, which also pays 3 to the same address. While a reorg has it, a payout of that 3
// waits for it. Once it landed again and failed, the repeat of one payout names and waits for what that one signed alone,
// whether the other is for another amount, address or coin.
func TestARepeatWaitsForWhatItsOwnDebtSignedAlone(t *testing.T) {
	t.Parallel()
	for column, value := range map[string]func(preparationFixture) string{
		"amount":              func(preparationFixture) string { return "2" },
		"destination_address": func(preparationFixture) string { return "0x000000000000000000000000000000000000dEaD" },
		"chain_asset_id":      func(fixture preparationFixture) string { return fixture.nativeAssetID.String() },
	} {
		t.Run("another "+column, func(t *testing.T) {
			t.Parallel()
			repeatBesideASecondPayout(t, column, value)
		})
	}
}

// One payment by hand for two equal payouts lands again with one of its two transfers: it answers for one, and nobody
// knows for which. The repeat waits, and names what may still pay, until another transaction holds the nonce of each.
func TestARepeatWaitsWhileThePaymentPaidOneOfTwoEqualPayouts(t *testing.T) {
	t.Parallel()
	secondHash := "0x" + strings.Repeat("f", 64)
	r, hash, paying, _ := paidByHandBesideASecondPayout(t, secondHash, "external_id",
		func(preparationFixture) string { return "the equal one" })
	fixture, db := r.fixture, r.fixture.db
	repeat := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	requireNobodySendsIt(t, fixture, repeat, hash, "a reorg has the payment")
	confirmAgainWithOneTransfer(t, db, paying)
	requireRepeatWaits(t, fixture, repeat, "the payment paid one of the two, and what both signed may pay")
	reconcilePayouts(t, fixture, treasuryNonceNode(r.signed, r.signed.Nonce()+1), 2)
	sinkProofs(t, db, fixture.blockchainID)
	requireNobodySendsIt(t, fixture, repeat, secondHash, "what the second payout signed may pay")
	reconcilePayouts(t, fixture, treasuryNonceNode(r.signed, r.signed.Nonce()+2), 2)
	sinkProofs(t, db, fixture.blockchainID)
	requireClaims(t, fixture, repeat)
}

// The same, but a person ended the payouts on proofs that a deeper reorg took, and the payment is back with one transfer.
// Both ended: it pays the repeat, whose page names it, and nobody ends the repeat as not paid past it. One ended: the
// transfer may be the other one's, and the repeat waits for what that one signed.
func TestARepeatOfAnEndedPayoutWhosePaymentIsBackWithOneOfTwoTransfers(t *testing.T) {
	t.Parallel()
	secondHash := "0x" + strings.Repeat("f", 64)
	for name, bothEnded := range map[string]bool{"both ended": true, "one ended": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, hash, paying, second := paidByHandBesideASecondPayout(t, secondHash, "external_id",
				func(preparationFixture) string { return "the equal one" })
			fixture, db, next := r.fixture, r.fixture.db, r.signed.Nonce()+1
			if bothEnded {
				next++
			}
			reconcilePayouts(t, fixture, treasuryNonceNode(r.signed, next), 2)
			sinkProofs(t, db, fixture.blockchainID)
			if _, err := opstest.Fail(t, db, r.first.WithdrawalID); err != nil {
				t.Fatalf("premise: end the first payout: %v", err)
			}
			if _, err := opstest.Fail(t, db, second); (err == nil) != bothEnded {
				t.Fatalf("premise: end the second payout: %v, want it ended: %v", err, bothEnded)
			}
			testutil.MustExec(t, db, `UPDATE evm_nonce_consumption_proofs SET retired_at = clock_timestamp()
				WHERE blockchain_id = ? AND retired_at IS NULL`, fixture.blockchainID)
			repeat := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
			confirmAgainWithOneTransfer(t, db, paying)
			if bothEnded {
				requireRepeatWaits(t, fixture, repeat, "the payment pays it")
				if ticks := ticksOfThePage(t, db, repeat); len(ticks) != 1 || ticks[0] != hash {
					t.Errorf("the page names %v as what paid the repeat, want the payment %s", ticks, hash)
				}
				_, err := opstest.Fail(t, db, repeat, r.first.TxHash, secondHash)
				opstest.RequireRefusal(t, err, ops.FailPayoutPaidAfterThePoint, "It was not paid past the payment")
				if !strings.Contains(err.Error(), hash) {
					t.Errorf("It was not paid answers %q, want it to name the payment %s", err, hash)
				}
				return
			}
			sinkProofs(t, db, fixture.blockchainID)
			reconcilePayouts(t, fixture, treasuryNonceNode(r.signed, next), 4)
			sinkProofs(t, db, fixture.blockchainID)
			requireNobodySendsIt(t, fixture, repeat, secondHash, "what the second payout signed may pay")
		})
	}
}

// Two payouts confirmed on one payment by hand that a reorg took; the second is a copy of the first but for one column,
// signed at the next nonce as secondHash. The payment also pays 3 to the same address.
func paidByHandBesideASecondPayout(
	t *testing.T, secondHash, column string, value func(preparationFixture) string,
) (r *rolledBackProof, hash string, paying, second uuid.UUID) {
	t.Helper()
	r = evictedProof(t)
	fixture, db, payout := r.fixture, r.fixture.db, r.first.WithdrawalID
	confirmPayoutChain(t, db, fixture.blockchainID, 1, 0)
	hash = payByHandAt(t, r, payout, fixture.signerAddress, r.signed.Nonce()-1, 1)
	r.prove(t, 2)
	if _, err := opstest.PaidBy(t, db, payout, hash); err != nil {
		t.Fatalf("premise: confirm the payout on the payment by hand: %v", err)
	}
	testutil.TreasuryWallet(t, db, fixture.blockchainID)
	if err := db.Raw(`SELECT id FROM chain_transactions WHERE tx_hash = ?`, hash).Row().Scan(&paying); err != nil {
		t.Fatal(err)
	}
	testutil.NameOutflow(t, db, payout, paying)
	second = uuid.New()
	copied := func(table, from, change string, values ...any) {
		t.Helper()
		testutil.WithTriggersDisabled(t, db, table, func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `INSERT INTO `+table+` SELECT (jsonb_populate_record(copied,
				jsonb_build_object('id', gen_random_uuid()) || `+change+`)).* FROM `+table+` AS copied WHERE `+from, values...)
		})
	}
	copied("withdrawals", "id = ?", `jsonb_build_object('id', ?::uuid, 'external_id', 'the second', 'tx_hash', ?::text, ?::text, ?::text)`,
		second, secondHash, column, value(fixture), payout)
	copied("evm_nonce_allocations", "withdrawal_id = ?", `jsonb_build_object('withdrawal_id', ?::uuid, 'nonce', nonce + 1,
		'allocation_fencing_token', allocation_fencing_token + 1000)`, second, payout)
	copied("signed_transaction_intents", "withdrawal_id = ?", `jsonb_build_object('withdrawal_id', ?::uuid, 'tx_hash', ?::text,
		'signed_transaction_sha256', sha256('the second'), 'evm_nonce_allocation_id',
		(SELECT id FROM evm_nonce_allocations WHERE withdrawal_id = ?), ?::text, ?::text)`, second, secondHash, second,
		column, value(fixture), payout)
	copied("chain_effects", "amount = 1.25 AND event_id IN (SELECT id FROM chain_events WHERE chain_transaction_id = ?)",
		`jsonb_build_object('effect_key', 'the 3', 'effect_index', 1000, 'amount', 3, 'raw_amount', '3')`, paying)
	// The proof a payout that was sent is confirmed elsewhere on: the reorg takes it too, and the lane proves it again.
	copied("evm_nonce_consumption_proofs", "blockchain_id = ?",
		`jsonb_build_object('nonce', nonce + 1, 'account_nonce', account_nonce + 1)`, fixture.blockchainID)
	reorgOutPayout(t, db, fixture.blockchainID, hash)
	rollBackAbove(t, fixture, 0, 9)
	return r, hash, paying, second
}

// The repeat waits, and Send anyway refuses and names the transaction that may still pay.
func requireNobodySendsIt(t *testing.T, fixture preparationFixture, repeat uuid.UUID, names, when string) {
	t.Helper()
	requireRepeatWaits(t, fixture, repeat, when)
	_, err := ops.ReleaseRepeatedPayout(t.Context(), fixture.db, releaseDoor(t, fixture.db, repeat, "another debt"))
	opstest.RequireRefusal(t, err, ops.RepeatedPayoutEarlierMayLand, when)
	if !strings.Contains(err.Error(), names) {
		t.Errorf("%s: Send anyway answers %q, want it to name %s", when, err, names)
	}
}

func repeatBesideASecondPayout(t *testing.T, column string, value func(preparationFixture) string) {
	t.Helper()
	// The second payout's hash sorts before the first one's.
	r, hash, paying, second := paidByHandBesideASecondPayout(t, "0x"+strings.Repeat("0", 64), column, value)
	fixture, db := r.fixture, r.fixture.db
	reconcilePayouts(t, fixture, treasuryNonceNode(r.signed, r.signed.Nonce()-1), 2)
	three := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "3")
	requireNobodySendsIt(t, fixture, three, hash, "the payment that also pays 3 may land")
	testutil.MustExec(t, db, `UPDATE withdrawals SET next_attempt_at = now() + interval '1 day' WHERE id = ?`, three)

	repeat := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	landInBlock(t, db, paying, 9, false)
	testutil.MustExec(t, db, `UPDATE chain_transactions SET state = 'confirmed', confirmed_at = now(),
		current_confirmation_count = required_confirmation_count, remaining_confirmation_count = 0, progress_percent = 100
		WHERE id = ?`, paying)
	requireNobodySendsIt(t, fixture, repeat, r.first.TxHash, "the payment failed and the first payout's own may pay")
	reconcilePayouts(t, fixture, treasuryNonceNode(r.signed, r.signed.Nonce()+1), 2)
	sinkProofs(t, db, fixture.blockchainID)
	var mayLand bool
	if err := db.Raw(`SELECT public.ended_payout_may_land(?)`, second).Row().Scan(&mayLand); err != nil || !mayLand {
		t.Fatalf("premise: what the second payout signed may land: %v (%v), want true", mayLand, err)
	}
	requireClaims(t, fixture, repeat)
}

// Puts a transaction a reorg took into the canonical block at position, not confirmed yet.
func landInBlock(t *testing.T, db *gorm.DB, transaction uuid.UUID, position int64, succeeded bool) {
	t.Helper()
	testutil.MustExec(t, db, `UPDATE chain_transactions AS landed
		   SET state = 'detected', succeeded = ?, reverted_at = NULL, confirmed_at = NULL, inclusion_block_id = block.id,
		       inclusion_position = block.position, inclusion_block_hash = block.block_hash
		  FROM chain_blocks AS block
		 WHERE landed.id = ? AND block.blockchain_id = landed.blockchain_id AND block.position = ?
		   AND block.status = 'canonical'`, succeeded, transaction, position)
}

func confirmAgainWithOneTransfer(t *testing.T, db *gorm.DB, transaction uuid.UUID) {
	t.Helper()
	landInBlock(t, db, transaction, 9, true)
	transferAgain(t, db, transaction, "")
	testutil.MustExec(t, db, `UPDATE chain_transactions SET state = 'confirmed', confirmed_at = now(),
		current_confirmation_count = required_confirmation_count, remaining_confirmation_count = 0, progress_percent = 100
		WHERE id = ?`, transaction)
}

// Writes the transfer of a transaction that landed again beside its orphaned record, retired, as the scanner does when the
// new block pays another address. The same transfer it would move to that block; either way one of them is canonical.
func transferAgain(t *testing.T, db *gorm.DB, transaction uuid.UUID, other string) {
	t.Helper()
	testutil.MustExec(t, db, `UPDATE chain_events SET event_key = event_key || '#superseded:' || id::text
		WHERE chain_transaction_id = ? AND event_kind = 'evm_erc20_transfer' AND status = 'orphaned'`, transaction)
	testutil.MustExec(t, db, `
		WITH again AS (
			INSERT INTO chain_events SELECT (jsonb_populate_record(was, jsonb_build_object('id', gen_random_uuid(),
				'event_key', split_part(was.event_key, '#', 1), 'status', 'canonical', 'finality', 'finalized',
				'block_id', landed.inclusion_block_id, 'block_position', landed.inclusion_position,
				'block_hash', landed.inclusion_block_hash))).*
			  FROM chain_events AS was JOIN chain_transactions AS landed ON landed.id = was.chain_transaction_id
			 WHERE landed.id = ? AND was.event_kind = 'evm_erc20_transfer' RETURNING id, chain_transaction_id)
		INSERT INTO chain_effects SELECT (jsonb_populate_record(moved, jsonb_build_object('id', gen_random_uuid(),
			'event_id', again.id, 'address', CASE WHEN moved.amount > 0 THEN COALESCE(NULLIF(?, ''), moved.address)
			                                      ELSE moved.address END))).*
		  FROM again JOIN chain_events AS was ON was.chain_transaction_id = again.chain_transaction_id
		                                     AND was.event_kind = 'evm_erc20_transfer'
		  JOIN chain_effects AS moved ON moved.event_id = was.id`, transaction, other)
}

// Nobody counted the treasury, so no incident names a payment by hand. The one that took the payout's nonce, or that of
// the payment a reorg took, pays the payout: "It was not paid" names it, in a block and confirmed.
func TestAPayoutPaidAtItsNonceByHandIsNotEndedOnATreasuryNobodyCounted(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		nonce uint64
		lost  bool
		other string // what makes it no transaction at that nonce; none: a person answers that it paid no payout
	}{
		"a stuck payout":                       {nonce: 7, other: `metadata = '{"nonce": 9}'`},
		"a stuck payout of a counted treasury": {nonce: 7},
		"a payout whose payment a reorg took":  {nonce: 8, lost: true, other: `sender_address = '0x' || repeat('e', 40)`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := evictedProof(t)
			db, payout := r.fixture.db, r.first.WithdrawalID
			confirmPayoutChain(t, db, r.fixture.blockchainID, 1, 0)
			if tc.lost {
				hash := payByHandAt(t, r, payout, r.fixture.signerAddress, tc.nonce, 1)
				r.prove(t, 2)
				if _, err := opstest.PaidBy(t, db, payout, hash); err != nil {
					t.Fatalf("premise: confirm the payout on the payment by hand: %v", err)
				}
				reorgOutPayout(t, db, r.fixture.blockchainID, hash)
				rollBackAbove(t, r.fixture, 0, 9)
			}
			reconcilePayouts(t, r.fixture, treasuryNonceNode(r.signed, tc.nonce+1), 2)
			sinkProofs(t, db, r.fixture.blockchainID)
			taker := "0x" + strings.Repeat("cd", 32)
			paying := testutil.RecordPaymentByHand(t, db, payout, taker, 1_000, 21_000, 0)
			testutil.MustExec(t, db, `UPDATE chain_transactions SET sender_address = ?, metadata = jsonb_build_object('nonce', ?::numeric)
				WHERE tx_hash = ?`, r.fixture.signerAddress, tc.nonce, taker)
			named := func(when string) {
				t.Helper()
				_, err := opstest.Fail(t, db, payout)
				opstest.RequireRefusal(t, err, ops.FailPayoutPaidAfterThePoint, when)
				if !strings.Contains(err.Error(), taker) {
					t.Errorf("%s the refusal does not name %s: %v", when, taker, err)
				}
				if listed := ticksOfThePage(t, db, payout); !slices.Equal(listed, []string{taker}) {
					t.Errorf("%s the payout's page lets a person tick %v, want %s", when, listed, taker)
				}
			}
			named("once it is confirmed")
			testutil.MustExec(t, db, `UPDATE chain_transactions SET state = 'detected', confirmed_at = NULL,
				current_confirmation_count = 0, remaining_confirmation_count = required_confirmation_count,
				progress_percent = 0 WHERE tx_hash = ?`, taker)
			named("while it waits for its confirmations")
			rename := func(from, to string) {
				testutil.WithTriggersDisabled(t, db, "chain_transactions", func(tx *gorm.DB) {
					testutil.MustExec(t, tx, `UPDATE chain_transactions SET tx_hash = ? WHERE tx_hash = ?`, to, from)
				})
			}
			if !tc.lost { // the payout's own transaction is no other one: it may still fail
				rename(taker, r.first.TxHash)
				_, err := opstest.Fail(t, db, payout)
				opstest.RequireRefusal(t, err, ops.PayoutSendMayLand, "while its own transaction waits for its confirmations")
				rename(r.first.TxHash, taker)
			}
			if tc.other == "" {
				testutil.TreasuryWallet(t, db, r.fixture.blockchainID)
				testutil.NameOutflow(t, db, payout, paying)
				testutil.MustExec(t, db, `UPDATE treasury_incidents SET acknowledged_at = clock_timestamp(),
					acknowledged_by = 'owner@example.test', acknowledgement_reason = 'checked', paid_no_payout = TRUE
					WHERE chain_transaction_id = ?`, paying)
			} else {
				testutil.MustExec(t, db, `UPDATE chain_transactions SET `+tc.other+` WHERE tx_hash = ?`, taker)
			}
			if failed, err := opstest.Fail(t, db, payout); err != nil || failed.Status != "failed" {
				t.Fatalf("with nothing that paid it at that nonce it answers %+v, %v; want the payout failed", failed, err)
			}
		})
	}
}

// The treasury sent the same address another amount at the payout's nonce: that is no payment of this payout.
func TestATransferOfAnotherAmountAtItsNonceHoldsNoPayout(t *testing.T) {
	t.Parallel()
	r := evictedProof(t)
	db, payout := r.fixture.db, r.first.WithdrawalID
	confirmPayoutChain(t, db, r.fixture.blockchainID, 1, 0)
	reconcilePayouts(t, r.fixture, treasuryNonceNode(r.signed, 8), 2)
	sinkProofs(t, db, r.fixture.blockchainID)
	taker := "0x" + strings.Repeat("cd", 32)
	testutil.RecordPaymentByHand(t, db, createPreparationWithdrawal(t, r.fixture, r.fixture.tokenAssetID, "2"), taker,
		1_000, 21_000, 0)
	testutil.MustExec(t, db, `UPDATE chain_transactions SET sender_address = ?, metadata = '{"nonce": 7}', state = 'detected',
		confirmed_at = NULL, current_confirmation_count = 0, remaining_confirmation_count = required_confirmation_count,
		progress_percent = 0 WHERE tx_hash = ?`, r.fixture.signerAddress, taker)
	if failed, err := opstest.Fail(t, db, payout); err != nil || failed.Status != "failed" {
		t.Fatalf("with only a transfer of another amount at its nonce it answers %+v, %v; want the payout failed", failed, err)
	}
}

// What the payout's page lists as a transfer that paid it (api/withdrawals.ts HELD_BY_SQL), read as the console's own
// role. A person ticks each one before "It was not paid", so the door may name no other.
func ticksOfThePage(t *testing.T, db *gorm.DB, payout uuid.UUID) (hashes []string) {
	t.Helper()
	source, err := os.ReadFile("../../../frontend/admin-app/src/api/withdrawals.ts")
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile("(?s)export const HELD_BY_SQL = `(.*?)`;").FindSubmatch(source)
	if found == nil {
		t.Fatal("api/withdrawals.ts holds no HELD_BY_SQL")
	}
	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(console *gorm.DB) {
		if err := console.Raw(`SELECT tx_hash FROM (`+strings.ReplaceAll(string(found[1]), "$1", "@payout")+`) AS page
			WHERE chain_transaction_id IS NOT NULL`, map[string]any{"payout": payout}).Scan(&hashes).Error; err != nil {
			t.Fatalf("the page's read as the console's role: %v", err)
		}
	})
	return hashes
}

func offChainByTheRunbook(t *testing.T, fixture preparationFixture) (listed []uuid.UUID) {
	t.Helper()
	var rows []struct{ ID uuid.UUID }
	query := testutil.DocsQuery(t, "operate/alerts/payouts.md", "SELECT payout.id, payout.kind, network.name")
	if err := fixture.db.Raw(query).Scan(&rows).Error; err != nil {
		t.Fatalf("run the runbook's query: %v", err)
	}
	for _, row := range rows {
		listed = append(listed, row.ID)
	}
	return listed
}

func fillPastTheDoor(t *testing.T, fixture preparationFixture, waiting uuid.UUID, nonce uint64) error {
	t.Helper()
	audit := uuid.New()
	testutil.MustExec(t, fixture.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		VALUES (?, 'admin_user', 'owner@example.test', 'withdrawal.nonce_gap_fill_requested', 'withdrawal', ?,
		        clock_timestamp())`, audit, waiting.String())
	return fixture.db.Exec(`
		INSERT INTO evm_nonce_gap_fills (blockchain_id, address, nonce, withdrawal_id, requested_by, reason, audit_event_id)
		VALUES (?, ?, ?, ?, 'owner@example.test', 'probe', ?)`, fixture.blockchainID, fixture.signerAddress, nonce,
		waiting, audit).Error
}

// A payout Fiatless never signed is paid by hand at nonce 6, where a fill was already asked for or had already ended.
// Once a reorg takes the payment, the lane neither signs nor sends that fill, and the door takes no other.
func TestTheLaneLeavesANonceToThePaymentAReorgTook(t *testing.T) {
	t.Parallel()
	for _, asked := range []bool{true, false} {
		t.Run(map[bool]string{true: "a fill asked for", false: "a fill that ended"}[asked], func(t *testing.T) {
			t.Parallel()
			r := evictedProof(t)
			confirmPayoutChain(t, r.fixture.db, r.fixture.blockchainID, 1, 0)
			waits, position := "7 above none 6 filled payment_at_nonce_reorged", int64(100)
			if asked {
				waits, position = "7 above 6 6 refused payment_at_nonce_reorged", 1
				if _, err := opstest.FillNonceGap(t, r.fixture.db, r.first.WithdrawalID, 6); err != nil {
					t.Fatal(err)
				}
			} else {
				landedFill(t, r.fixture, r.signed, r.first.WithdrawalID, 6, true)
			}
			unsigned := createPreparationWithdrawal(t, r.fixture, r.fixture.tokenAssetID, "1.5")
			hash := payByHandAt(t, r, unsigned, r.fixture.signerAddress, 6, position)
			if _, err := opstest.PaidBy(t, r.fixture.db, unsigned, hash); err != nil {
				t.Fatalf("premise: confirm the unsigned payout on the payment by hand: %v", err)
			}
			_, err := opstest.FillNonceGap(t, r.fixture.db, r.first.WithdrawalID, 6)
			opstest.RequireRefusal(t, err, ops.GapFillAlreadyRequested, "a second fill while the payment stands")
			reorgOutPayout(t, r.fixture.db, r.fixture.blockchainID, hash)
			rollBackAbove(t, r.fixture, 0, 9)
			if sent := laneSends(t, r.fixture, treasuryNonceNode(r.signed, 6)); !slices.Equal(sent, []uint64{7}) {
				t.Errorf("the lane sends %v, want the payout at 7 alone", sent)
			}
			requireWaitingNonce(t, r.fixture.db, r.first.WithdrawalID, nil, waits)
			_, err = opstest.FillNonceGap(t, r.fixture.db, r.first.WithdrawalID, 6)
			opstest.RequireRefusal(t, err, ops.GapFillPaymentReorged, "another fill")
		})
	}
}
