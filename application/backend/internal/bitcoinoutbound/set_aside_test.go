package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// One payout among ten whose spend paid nobody is refused until set aside; the nine others settle around it.
func TestABitcoinSettlementTheLedgerKeepsRefusingIsSetAsideAndTheOthersSettle(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	payouts := []uuid.UUID{f.withdrawalID}
	for range 9 {
		payouts = append(payouts, f.seedWithdrawal(t, "0.005"))
	}
	for vout := range payouts {
		f.fund(t, nonPalindromicTxID, vout, 900_000)
	}
	poison := payouts[3]
	for range payouts {
		execution := f.claim(t)
		prepared, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer, f.request())
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		outpoints := f.spentOutpoints(t, prepared.CoinReservationID)
		if _, err := f.store.Broadcast(context.Background(), prepared, 0,
			func(context.Context, []byte) (SendOutcome, string, error) { return SendAccepted, prepared.TxID, nil }); err != nil {
			t.Fatalf("broadcast: %v", err)
		}
		// The poison's spend pays its destination nothing: the ledger refuses it until someone rules.
		f.credited = ""
		if prepared.WithdrawalID == poison {
			f.credited = "0"
		}
		f.observeSpend(t, prepared.TxID, outpoints)
	}
	f.credited = ""
	f.asRuntime(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}, func(worker *Worker) {
		refused := 0
		for pass := 0; pass < len(payouts)-1+quarantine.Threshold; pass++ {
			err := worker.SettleNext(context.Background())
			if errors.Is(err, outbound.ErrSettlementRefused) && strings.Contains(err.Error(), poison.String()) {
				refused++
			} else if err != nil {
				t.Fatalf("pass %d: %v", pass, err)
			}
		}
		if refused != quarantine.Threshold {
			t.Fatalf("the poison was refused %d times, want %d", refused, quarantine.Threshold)
		}
	})
	// A new process: only the database remembers the case.
	f.asRuntime(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}, func(worker *Worker) {
		if err := worker.SettleNext(context.Background()); err != nil {
			t.Fatalf("after a restart the lane = %v, want the poison passed by", err)
		}
	})
	others := append(append([]uuid.UUID{}, payouts[:3]...), payouts[4:]...)
	if got := f.scalar(t, `SELECT string_agg(DISTINCT status, ',') FROM withdrawals WHERE id IN ?`, others); got != "confirmed" {
		t.Fatalf("the other nine are %s, want all confirmed", got)
	}
	want := fmt.Sprintf("operator_attention/%d/%s SQLSTATE 23514", quarantine.Threshold, outbound.SettlementRefusedCode)
	if got := testutil.SetAsideState(t, f.db, quarantine.Payout, poison); got != want {
		t.Fatalf("the poison is %s, want %s", got, want)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, poison.String()); got != "broadcast" {
		t.Fatalf("the poison is %s, want still broadcast with its holds", got)
	}
}
