package xrploutbound

import (
	"context"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A person's transfer is found to have paid the payout between its claim and its signature: it is not signed, spends one
// attempt and waits for a person, and the payout behind it goes out. One the node had refused keeps the version it
// signed and its holds.
func TestAnXRPLPayoutPaidAfterItsClaimIsNotSignedAndTheNextOneGoes(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		before func(*testing.T, *fixture)
		want   string
	}{
		"never signed": {func(*testing.T, *fixture) {}, "queued/1/signing_failed/0/0"},
		"signed before": {func(t *testing.T, f *fixture) {
			f.signings(t, false, SendRejected)
			f.ingestThrough(t, 1001)
		}, "queued/2/signing_failed/1/2"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			test.before(t, f)
			opstest.PaidByHandAtItsClaim(t, f.db, f.withdrawalID, strings.Repeat("AB", 32), 2000, 12)
			next := f.seedPayout(t, "1")
			node := &reserveNode{balance: 50_000_000}
			f.asRuntime(t, node, func(_ *Store, worker *Worker) {
				for cycle := range 4 {
					err := worker.ProcessNext(context.Background())
					if cycle == 0 {
						testutil.RequireRefusal(t, err, "55000", "payout_repeats_outflow", "sign the paid payout")
					} else if err != nil {
						t.Fatalf("cycle %d: %v", cycle, err)
					}
					f.due(t, f.withdrawalID)
				}
			})
			opstest.RequireWaitsForAPerson(t, f.db, f.withdrawalID, test.want)
			if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, next); got != "broadcast" ||
				node.submitted != 1 {
				t.Fatalf("the payout behind it is %s after %d sends, want it broadcast by the one send", got, node.submitted)
			}
		})
	}
}
