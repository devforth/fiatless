package bitcoinoutbound

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A person's transfer is found to have paid the payout between its claim and its signature: it is not signed, spends one
// attempt and waits for a person, and the payout behind it goes out. One already sent, signed again as the fee rose,
// keeps its version, its holds and its coin.
func TestABitcoinPayoutPaidAfterItsClaimIsNotSignedAndTheNextOneGoes(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		sent bool
		want string
	}{
		"never signed":           {false, "queued/1/signing_failed/0/0"},
		"sent, then a fee raise": {true, "queued/2/signing_failed/1/2"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newOutboundFixture(t)
			coin := f.fund(t, nonPalindromicTxID, 0, 900_000)
			node := &wireNode{outcome: SendAmbiguous, err: errors.New("connection reset by peer")}
			if test.sent {
				f.resendCycles(t, node, 10, 1)
			}
			opstest.PaidByHandAtItsClaim(t, f.db, f.withdrawalID, paidElsewhere, 6, 1130)
			f.fund(t, strings.Repeat("7d", 32), 0, 5_000_000)
			next := f.seedWithdrawal(t, "0.004")
			node.wires, node.outcome, node.err = nil, SendAccepted, nil
			f.asRuntime(t, node, &stubFees{rate: 20}, func(worker *Worker) {
				for cycle := range 4 {
					f.retryDue(t)
					err := worker.ProcessNext(context.Background())
					if cycle == 0 {
						testutil.RequireRefusal(t, err, "55000", "payout_repeats_outflow", "sign the paid payout")
					} else if err != nil {
						t.Fatalf("cycle %d: %v", cycle, err)
					}
				}
			})
			opstest.RequireWaitsForAPerson(t, f.db, f.withdrawalID, test.want)
			if got := f.scalar(t, `SELECT coin.status || ' ' || COALESCE(held.withdrawal_id::text, '-') FROM bitcoin_utxos AS coin
				  LEFT JOIN bitcoin_utxo_reservations AS held ON held.id = coin.reserved_by_reservation_id
				 WHERE coin.id = ?`, coin); test.sent && got != "reserved "+f.withdrawalID.String() {
				t.Fatalf("the sent payout's coin is %s, want reserved by the payout", got)
			}
			if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, next); got != "broadcast" ||
				len(node.wires) != 1 {
				t.Fatalf("the payout behind it is %s after %d sends, want it broadcast by the one send", got, len(node.wires))
			}
		})
	}
}
