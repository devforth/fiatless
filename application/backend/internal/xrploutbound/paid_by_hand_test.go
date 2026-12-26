package xrploutbound

import (
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A payment someone sent by hand ends the payout it paid: one that never signed at once, one that signed once its last
// ledger has passed, wherever the lane left it.
func TestAPaymentByHandEndsAnXRPLPayout(t *testing.T) {
	t.Parallel()
	for name, sign := range map[string]func(t *testing.T, f *fixture) (dies func()){
		"never signed": func(*testing.T, *fixture) func() { return nil },
		"sent": func(t *testing.T, f *fixture) func() {
			f.broadcastAccepted(t)
			return func() { f.ingestThrough(t, closedAfter(1020)) }
		},
		"refused by the node and queued": func(t *testing.T, f *fixture) func() {
			f.signings(t, false, SendRejected)
			return func() { f.ingestThrough(t, closedAfter(1020)) }
		},
		"queued again after its send expired": func(t *testing.T, f *fixture) func() {
			f.park(t)
			f.ingestThrough(t, closedAfter(1020))
			if err := f.recover(t); err != nil {
				t.Fatalf("requeue the expired send: %v", err)
			}
			if got := f.status(t); got != "queued" {
				t.Fatalf("premise: the payout is %s, want queued", got)
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			dies := sign(t, f)
			paying := testutil.RecordPaymentByHand(t, f.db, f.withdrawalID, strings.Repeat("AB", 32), 900, 12, 0)
			opstest.EndsOnATransferByHand(t, f.db, f.withdrawalID, paying, dies)
		})
	}
}

// XRPL hashes are stored in upper case; some tools print them in lower case.
func TestAnXRPLHashGivenInLowerCaseIsFound(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	hash := strings.Repeat("AB", 32)
	testutil.RecordPaymentByHand(t, f.db, f.withdrawalID, hash, 900, 12, 0)
	paid, err := opstest.PaidBy(t, f.db, f.withdrawalID, strings.ToLower(hash))
	if err != nil || paid.Status != "confirmed" || paid.TxHash != hash {
		t.Fatalf("This transaction paid it = %+v, %v; want the payout confirmed on %s", paid, err, hash)
	}
}
