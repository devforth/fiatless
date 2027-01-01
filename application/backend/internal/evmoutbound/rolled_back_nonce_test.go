package evmoutbound

import (
	"cmp"
	"math/big"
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
		WHERE moved.id = ? AND (moved.status = 'confirmed' AND `+outbound.OffChain("moved")+`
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
		})
	}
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
