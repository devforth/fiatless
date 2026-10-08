package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"fiatless/internal/outbound"
	"fiatless/internal/quarantine"
	"fiatless/internal/testutil"
)

// A settlement the ledger refused was taken again on every pass, for good; now it waits for an operator.
func TestABitcoinSettlementTheLedgerKeepsRefusingIsSetAside(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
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
	f.observeSpend(t, prepared.TxID, []string{"0x" + nonPalindromicTxID + ":0"})
	mustExec(t, f.db, `
		CREATE FUNCTION test_refuse_settlement() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION '`+injectedRefusal+`' USING ERRCODE = '23514';
		END $$`)
	mustExec(t, f.db, `
		CREATE CONSTRAINT TRIGGER test_refuse_settlement AFTER INSERT ON project_asset_postings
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
	mustExec(t, f.db, `DROP TRIGGER test_refuse_settlement ON project_asset_postings`)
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
