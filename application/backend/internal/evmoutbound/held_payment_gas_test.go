package evmoutbound

import (
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

// With HOLD_PAYMENTS on, a gas top-up whose deposit shows its sweep's whole fee is still sent unless the ledger
// confirmed that coin and no payment there waits for it: a payment that landed since the plan is not gas. Turned off, it
// frees no payment that still waits.
func TestAGasTopUpTakesNoPaymentForGas(t *testing.T) {
	t.Cleanup(func() { outbound.HoldPayments.Store(false) })
	const there, sent = "failed/1/gas_already_there/0/0/gas_already_there", "broadcast/1/-/1/2/-"
	for name, test := range map[string]struct {
		off, confirmed, held bool
		want                 string
	}{
		"a payment not confirmed yet":        {want: sent},
		"a payment that waits for the shop":  {confirmed: true, held: true, want: sent},
		"coin the ledger has, nobody's wait": {confirmed: true, want: there},
		"turned off, one still waits":        {off: true, confirmed: true, held: true, want: sent},
		"turned off, none waits":             {off: true, want: there},
	} {
		t.Run(name, func(t *testing.T) {
			outbound.HoldPayments.Store(!test.off)
			f := seedSweepFixture(t)
			source := f.source(t, 12)
			topUp, _ := f.toppedUpSweep(t, source, "0.001", "100", roomyFee)
			if test.confirmed {
				payment := testutil.SeedCustomerPayment(t, f.db, source.walletID, f.nativeAssetID, weiText(feeCap()))
				if test.held {
					testutil.HoldPayment(t, f.db, payment, source.walletID, f.nativeAssetID)
				}
			}
			node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000),
				deposits: map[common.Address]*big.Int{common.HexToAddress(source.address): feeCap()}}
			asRuntime(t, f.preparationFixture, map[uuid.UUID]NodeRPC{f.blockchainID: node},
				func(worker *Worker) { cycle(t, worker, 1) })
			if state := sweepState(t, f.db, topUp); state != test.want {
				t.Fatalf("the top-up is %s with %d sent, want %s", state, len(node.sent), test.want)
			}
		})
	}
}
