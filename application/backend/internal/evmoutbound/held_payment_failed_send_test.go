package evmoutbound

import (
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
)

// A held payment's send the chain failed is not ended while a reorg the scanner follows can take its failure: it stays
// live, so the shop is not asked again. Once the failure is below that depth, read by a healthy scanner, it ends failed
// and the shop is asked. One that paid ends at once.
func TestAHeldPaymentsFailedSendEndsOnlyBelowTheFollowedDepth(t *testing.T) {
	t.Parallel()
	for name, succeeded := range map[string]bool{"failed": false, "paid": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := seedSweepFixture(t)
			source := f.source(t, 62)
			hold := f.sentAway(t, source, f.tokenAssetID, "100")
			send := testutil.QueueSend(t, f.db, hold, "100", roomyFee)
			node := sweepNode(ether("2"), big.NewInt(200_000_000))
			f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
			if len(node.sent) != 1 {
				t.Fatalf("premise: %d sent; %s", len(node.sent), sweepState(t, f.db, send))
			}
			f.land(t, node.sent[0], succeeded, true, source.lower(), shopAddress, f.tokenAssetID, 6)
			// The lane's own settlement, at the depth its worker was built with (testReorgDepth).
			state := func() string {
				t.Helper()
				f.asSweeper(t, node, func(worker *Worker) {
					if err := worker.SettleNext(t.Context()); err != nil {
						t.Fatal(err)
					}
				})
				asked, err := outbound.AskAgain(f.db, hold, testutil.AnsweredAt(t, f.db, hold),
					outbound.ProtocolExecutionFailed)
				if err != nil {
					t.Fatal(err)
				}
				var status string
				if err := f.db.Raw(`SELECT status FROM withdrawals WHERE id = ?`, send).Row().Scan(&status); err != nil {
					t.Fatal(err)
				}
				return fmt.Sprintf("%s, asked again: %t", status, asked)
			}
			if succeeded {
				if got := state(); got != "confirmed, asked again: false" {
					t.Fatalf("the paid send is %s, want it ended at once", got)
				}
				return
			}
			landedAt := f.tip(t)
			for above := range int64(testReorgDepth) {
				confirmPayoutChain(t, f.db, f.blockchainID, 1, landedAt+above)
				if got := state(); got != "broadcast, asked again: false" {
					t.Fatalf("%d blocks above its failure the send is %s, want it live and the shop not asked", above, got)
				}
			}
			confirmPayoutChain(t, f.db, f.blockchainID, 1, landedAt+testReorgDepth)
			stale := `UPDATE chain_sync_checkpoints SET scanner_stale = ? WHERE blockchain_id = ?`
			testutil.MustExec(t, f.db, stale, true, f.blockchainID)
			if got := state(); got != "broadcast, asked again: false" {
				t.Fatalf("with a stale scanner the send is %s, want it live and the shop not asked", got)
			}
			testutil.MustExec(t, f.db, stale, false, f.blockchainID)
			if got := state(); got != "failed, asked again: true" {
				t.Fatalf("below the followed depth the send is %s, want it ended and the shop asked", got)
			}
		})
	}
}

// While its failure is above the followed depth a reorg can take it: the send is still live, so the lane sends the same
// bytes again, and the shop is still not asked.
func TestAHeldPaymentsFailedSendAReorgTookGoesOutAgainWhileItIsLive(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 64)
	hold := f.sentAway(t, source, f.tokenAssetID, "100")
	send := testutil.QueueSend(t, f.db, hold, "100", roomyFee)
	node := sweepNode(ether("2"), big.NewInt(200_000_000))
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
	if len(node.sent) != 1 {
		t.Fatalf("premise: %d sent; %s", len(node.sent), sweepState(t, f.db, send))
	}
	var failure models.ChainTransaction
	if err := f.db.First(&failure, "id = ?", f.land(t, node.sent[0], false, true, source.lower(), shopAddress,
		f.tokenAssetID, 6)).Error; err != nil {
		t.Fatal(err)
	}
	again := sweepNode(ether("2"), big.NewInt(200_000_000))
	again.header = &types.Header{Number: big.NewInt(1), BaseFee: big.NewInt(1)}
	f.asSweeper(t, again, func(worker *Worker) {
		worker.retryDelay = time.Microsecond
		if err := worker.SettleNext(t.Context()); err != nil {
			t.Fatal(err)
		}
		reverseCanonicalOutbound(t, canonicalSettlementFixture{broadcast: broadcastFixture{db: f.db, store: f.store},
			transaction: failure}, "held-send-reorg")
		if err := worker.ReconcileNext(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
	asked, err := outbound.AskAgain(f.db, hold, testutil.AnsweredAt(t, f.db, hold), outbound.ProtocolExecutionFailed)
	if err != nil || asked || len(again.sent) != 1 || string(again.sent[0]) != string(node.sent[0]) {
		t.Fatalf("after the reorg the lane sent %d transactions, the send is %s and the shop was asked again: %t (%v); "+
			"want the same bytes once, the send live and no question", len(again.sent), sweepState(t, f.db, send), asked, err)
	}
}

// A held payment's first send failed, the shop answered again and the second send paid. A reorg takes both: the lane
// sends the paid one again and never the failed one, so one transaction of the gateway pays for one held payment.
func TestAHeldPaymentsFailedSendIsNeverSentAgain(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 61)
	hold := f.sentAway(t, source, f.tokenAssetID, "100")
	first := testutil.QueueSend(t, f.db, hold, "100", roomyFee)
	node := sweepNode(ether("2"), big.NewInt(200_000_000))
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
	if len(node.sent) != 1 {
		t.Fatalf("premise: %d sent; %s", len(node.sent), sweepState(t, f.db, first))
	}
	firstBytes := node.sent[0]
	landed := f.land(t, firstBytes, false, true, source.lower(), shopAddress, f.tokenAssetID, 6)
	f.settle(t)
	asked, err := outbound.AskAgain(f.db, hold, testutil.AnsweredAt(t, f.db, hold), outbound.ProtocolExecutionFailed)
	if err != nil || !asked {
		t.Fatalf("premise: asked again %t %v", asked, err)
	}
	testutil.MustExec(t, f.db, `UPDATE payment_holds SET status = 'sending', destination_address = ?,
		answered_at = clock_timestamp() WHERE id = ?`, shopAddress, hold)
	second := testutil.QueueSend(t, f.db, hold, "100", roomyFee)
	node = sweepNode(ether("2"), big.NewInt(200_000_000))
	node.nonce, node.canonicalNonce = 1, 1
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
	if len(node.sent) != 1 {
		t.Fatalf("premise: second %d sent; %s", len(node.sent), sweepState(t, f.db, second))
	}
	paidBy := f.land(t, node.sent[0], true, true, source.lower(), shopAddress, f.tokenAssetID, 6)
	f.settle(t)
	if err := outbound.EndReturn(f.db, hold); err != nil {
		t.Fatal(err)
	}
	for _, id := range []uuid.UUID{landed, paidBy} {
		var transaction models.ChainTransaction
		if err := f.db.First(&transaction, "id = ?", id).Error; err != nil {
			t.Fatal(err)
		}
		reverseCanonicalOutbound(t, canonicalSettlementFixture{broadcast: broadcastFixture{db: f.db, store: f.store},
			transaction: transaction}, "held-send-reorg")
	}
	again := sweepNode(ether("2"), big.NewInt(200_000_000))
	again.header = &types.Header{Number: big.NewInt(1), BaseFee: big.NewInt(1)}
	f.asSweeper(t, again, func(worker *Worker) {
		worker.retryDelay = time.Microsecond
		if err := worker.ReconcileNext(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
	if len(again.sent) != 1 || string(again.sent[0]) == string(firstBytes) {
		t.Fatalf("after the reorg the lane sent %d transactions (first %s, second %s), want the paid one alone",
			len(again.sent), sweepState(t, f.db, first), sweepState(t, f.db, second))
	}
}
