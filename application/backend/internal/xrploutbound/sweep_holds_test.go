package xrploutbound

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A queued sweep that finds only a held payment's money at its address ends unsigned.
func TestAnXRPLSweepTakesNoHeldPaymentsMoney(t *testing.T) {
	t.Parallel()
	s := newSweepFixture(t)
	testutil.HoldPayment(t, s.db, testutil.SeedCustomerPayment(t, s.db, s.deposit.WalletID, s.assetID, "20"),
		s.deposit.WalletID, s.assetID)
	id := s.sweep(t, "20", 1_000)
	s.run(t)
	if got := s.state(t, id); got != "failed/1/"+outbound.SweepNotAdmittedCode+"/0" || len(s.node.sent) != 0 {
		t.Fatalf("the sweep is %s with %d sent, want it ended unsigned", got, len(s.node.sent))
	}
}
