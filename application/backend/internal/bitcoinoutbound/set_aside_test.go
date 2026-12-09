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

// A settlement the ledger refused was taken again on every pass, for good; now it waits for an operator.
func TestABitcoinSettlementTheLedgerKeepsRefusingIsSetAside(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	refusedID := f.withdrawalID
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, 0,
		func(context.Context, []byte) (SendOutcome, string, error) { return SendAccepted, prepared.TxID, nil }); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	f.observeSpend(t, prepared.TxID, []string{nonPalindromicTxID + ":0"})
	mustExec(t, f.db, `
		CREATE FUNCTION test_refuse_settlement() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION '`+injectedRefusal+`' USING ERRCODE = '23514';
		END $$`)
	mustExec(t, f.db, `
		CREATE CONSTRAINT TRIGGER test_refuse_settlement AFTER INSERT ON ledger_postings
		NOT DEFERRABLE FOR EACH ROW EXECUTE FUNCTION test_refuse_settlement()`)

	f.asRuntime(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}, func(worker *Worker) {
		for pass := 1; pass <= quarantine.Threshold; pass++ {
			if err := worker.SettleNext(context.Background()); !errors.Is(err, outbound.ErrSettlementRefused) {
				t.Fatalf("pass %d = %v, want the payout's settlement refused", pass, err)
			}
		}
		if err := worker.SettleNext(context.Background()); err != nil {
			t.Fatalf("the pass after the payout was set aside = %v, want nothing to settle", err)
		}
	})
	want := fmt.Sprintf("operator_attention/%d/%s SQLSTATE 23514", quarantine.Threshold, outbound.SettlementRefusedCode)
	if got := testutil.SetAsideState(t, f.db, quarantine.Payout, refusedID); got != want {
		t.Fatalf("the refused payout is %s, want %s", got, want)
	}
	testutil.ReturnSetAside(t, f.db, refusedID)
	mustExec(t, f.db, `DROP TRIGGER test_refuse_settlement ON ledger_postings`)
	f.asRuntime(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}, func(worker *Worker) {
		if err := worker.SettleNext(context.Background()); err != nil {
			t.Fatalf("settle the returned payout: %v", err)
		}
	})
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, refusedID.String()); got != "confirmed" {
		t.Fatalf("the returned payout is %s, want confirmed", got)
	}
	if got := testutil.SetAsideState(t, f.db, quarantine.Payout, refusedID); got != "none" {
		t.Fatalf("the settled payout still carries %s", got)
	}
}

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
