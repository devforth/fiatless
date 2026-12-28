package evmoutbound

import (
	"math/big"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Queued before the payment it now finds: with the payment held, a sweep of its coin ends unread and unsigned; a sweep
// of money that is there beside it is signed, however the address is spelled in either.
func TestAnEVMSweepTakesNoHeldPaymentsMoney(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	held, free := f.source(t, 41), f.source(t, 42)
	testutil.HoldPayment(t, f.db, testutil.SeedCustomerPayment(t, f.db, held.walletID, f.nativeAssetID, "1"),
		held.walletID, f.nativeAssetID)
	refused := f.sweep(t, f.db, held, f.nativeAssetID, "1", roomyFee, nil)
	testutil.SeedCustomerPayment(t, f.db, free.walletID, f.nativeAssetID, "1")
	testutil.HoldPayment(t, f.db, testutil.SeedCustomerPayment(t, f.db, free.walletID, f.nativeAssetID, "3"),
		free.walletID, f.nativeAssetID)
	taken := f.sweep(t, f.db, free, f.nativeAssetID, "1", roomyFee, nil)

	node := sweepNode(ether("5"), big.NewInt(0))
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 2) })
	if state := sweepState(t, f.db, refused); state != "failed/0/"+outbound.SweepNotAdmittedCode+"/0/0/"+
		outbound.SweepNotAdmittedCode {
		t.Fatalf("the sweep of the held payment's money is %s, want it ended unsigned", state)
	}
	if state := sweepState(t, f.db, taken); !strings.HasPrefix(state, "broadcast/1/") || len(node.sent) != 1 {
		t.Fatalf("the sweep of the money beside a held payment is %s after %d sends, want it sent", state, len(node.sent))
	}
}

// Held between the claim and the signature: the signing transaction asks again and nothing is signed.
func TestAnEVMSweepClaimedBeforeAHoldIsNotSigned(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 43)
	payment := testutil.SeedCustomerPayment(t, f.db, source.walletID, f.nativeAssetID, "1")
	sweepID := f.sweep(t, f.db, source, f.nativeAssetID, "1", roomyFee, nil)
	node := &actingNode{fakeOutboundNode: sweepNode(ether("2"), nil), onHead: func() {
		if state := sweepState(t, f.db, sweepID); !strings.HasPrefix(state, "signing/1/") {
			t.Errorf("premise: the sweep is %s when the payment is held, want it claimed", state)
		}
		testutil.HoldPayment(t, f.db, payment, source.walletID, f.nativeAssetID)
	}}
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
	if state := sweepState(t, f.db, sweepID); state != "queued/1/prepare_failed/0/0/-" || len(node.sent) != 0 {
		t.Fatalf("the sweep is %s after %d sends, want nothing signed or sent", state, len(node.sent))
	}
	f.asSweeper(t, node.fakeOutboundNode, func(worker *Worker) {
		testutil.MustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, sweepID)
		cycle(t, worker, 1)
	})
	if state := sweepState(t, f.db, sweepID); !strings.HasPrefix(state, "failed/1/"+outbound.SweepNotAdmittedCode) {
		t.Fatalf("on its next claim the sweep is %s, want it ended", state)
	}
}
