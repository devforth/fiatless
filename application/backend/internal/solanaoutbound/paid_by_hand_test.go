package solanaoutbound

import (
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A payment someone sent by hand ends the payout it paid: one that never signed at once, one that signed once its
// blockhash has expired. The rent of an account the payment opened leaves the ledger too.
func TestAPaymentByHandEndsASolanaPayout(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		open func(t *testing.T) *fixture
		sign func(t *testing.T, f *fixture) (dies func())
		rent int64
	}{
		"never signed": {newFixture, func(*testing.T, *fixture) func() { return nil }, 0},
		"a token to a new account, never signed": {newSPLFixture, func(*testing.T, *fixture) func() { return nil },
			destinationRentLamports},
		"a token to an open account, never signed": {newSPLFixture, func(*testing.T, *fixture) func() { return nil }, 0},
		"sent": {newFixture, func(t *testing.T, f *fixture) func() {
			f.accepted(t, 100_000, 100_100)
			return func() { f.recordIngestedHeight(t, pastExpiry) }
		}, 0},
		"queued again after its send expired": {newFixture, func(t *testing.T, f *fixture) func() {
			f.accepted(t, 100_000, 100_100)
			if err := f.recover(t, pastExpiry, pastExpiry); err != nil {
				t.Fatalf("requeue the expired send: %v", err)
			}
			if got := f.status(t); got != "queued" {
				t.Fatalf("premise: the payout is %s, want queued", got)
			}
			return nil
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := test.open(t)
			dies := test.sign(t, f)
			paying := testutil.RecordPaymentByHand(t, f.db, f.withdrawalID, strings.Repeat("5Kd3", 22), 9, 5000, test.rent)
			opstest.EndsOnATransferByHand(t, f.db, f.withdrawalID, paying, dies)
		})
	}
}
