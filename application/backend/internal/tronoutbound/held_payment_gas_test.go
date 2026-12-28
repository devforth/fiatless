package tronoutbound

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// With HOLD_PAYMENTS on, a gas top-up whose deposit shows its sweep's whole fee is still sent unless the ledger
// confirmed that TRX and no payment there waits for it: a payment that landed since the plan is not gas. Turned off, it
// frees no payment that still waits.
func TestATronGasTopUpTakesNoPaymentForGas(t *testing.T) {
	t.Cleanup(func() { outbound.HoldPayments.Store(false) })
	const (
		there = "failed gas_already_there gas_already_there attempts=1 intents=0 holds=-"
		sent  = "broadcast - - attempts=1 intents=1 holds=network_fee:1.1,principal:2"
	)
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
			f := newSweepFixture(t)
			token := f.sweepableToken(t)
			wallet, deposit := f.depositWallet(t, 4)
			topUp, _ := f.toppedUpSweep(t, token.assetID, wallet, deposit, "2", "5")
			if test.confirmed {
				payment := testutil.SeedCustomerPayment(t, f.db, wallet, f.assetID, "2")
				if test.held {
					testutil.HoldPayment(t, f.db, payment, wallet, f.assetID)
				}
			}
			treasury := &treasuryNode{trx: plentySun, held: map[string]int64{deposit: tokenSweepCapSun}}
			f.asRuntime(t, treasury, func(_ *Store, worker *Worker) { f.cycle(t, worker, 1) })
			if got := f.text(t, sweepState, topUp); got != test.want {
				t.Fatalf("the top-up = %q with %d sent, want %q", got, treasury.sent, test.want)
			}
		})
	}
}
