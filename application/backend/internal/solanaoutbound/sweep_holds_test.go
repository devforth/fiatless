package solanaoutbound

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A queued sweep that finds only a held payment's money at its address ends unsigned.
func TestASolanaSweepTakesNoHeldPaymentsMoney(t *testing.T) {
	t.Parallel()
	s := newSweepFixture(t)
	testutil.HoldPayment(t, s.db, testutil.SeedCustomerPayment(t, s.db, s.wallet, s.nativeAssetID, "1"), s.wallet,
		s.nativeAssetID)
	id := s.sweep(t, s.nativeAssetID, "1", testFee)
	s.run(t, 1)
	if got := s.state(t, id); got != "failed/1/"+outbound.SweepNotAdmittedCode+"/0/1" || s.node.sent != 0 {
		t.Fatalf("the sweep is %s with %d sent, want it ended unsigned", got, s.node.sent)
	}
}
