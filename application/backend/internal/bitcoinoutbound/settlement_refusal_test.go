package bitcoinoutbound

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
)

const injectedRefusal = "the ledger refuses this settlement"

// Settlement takes the oldest consumed reservation first. A refused one is recorded and set aside,
// so the payouts behind it settle.
func TestARefusedBitcoinSettlementDoesNotHoldBackThePayoutsBehindIt(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	f.fund(t, nonPalindromicTxID, 1, 400_000)
	refusedID := f.withdrawalID
	send := func() string {
		t.Helper()
		execution := f.claim(t)
		prepared, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer, f.request())
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		if _, err := f.store.Broadcast(context.Background(), prepared, 0,
			func(context.Context, []byte) (SendOutcome, string, error) {
				return SendAccepted, prepared.TxID, nil
			}); err != nil {
			t.Fatalf("broadcast: %v", err)
		}
		return prepared.TxID
	}
	refusedTx := send()
	laterID := f.seedWithdrawal(t, "0.001")
	laterTx := send()
	coins := f.scalar(t, `
		SELECT string_agg(coin.vout::text, ',' ORDER BY reservation.withdrawal_id = ?)
		  FROM bitcoin_utxos AS coin
		  JOIN bitcoin_utxo_reservations AS reservation ON reservation.id = coin.reserved_by_reservation_id
		 WHERE reservation.withdrawal_id IN (?, ?)`, laterID, refusedID, laterID)
	if coins != "0,1" {
		t.Fatalf("refused,later payouts hold coins %s, want 0,1", coins)
	}
	// The refused payout's spend is ingested first, so its reservation is the oldest consumed one.
	f.observeSpend(t, refusedTx, []string{nonPalindromicTxID + ":0"})
	f.observeSpend(t, laterTx, []string{nonPalindromicTxID + ":1"})
	mustExec(t, f.db, `
		CREATE FUNCTION test_refuse_settlement() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.withdrawal_id = '`+refusedID.String()+`'::uuid THEN
				RAISE EXCEPTION '`+injectedRefusal+`' USING ERRCODE = '23514';
			END IF;
			RETURN NULL;
		END $$`)
	mustExec(t, f.db, `
		CREATE CONSTRAINT TRIGGER test_refuse_settlement AFTER INSERT ON ledger_postings
		NOT DEFERRABLE FOR EACH ROW EXECUTE FUNCTION test_refuse_settlement()`)

	var passes []error
	f.asRuntime(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}, func(worker *Worker) {
		for pass := 0; pass < 2; pass++ {
			passes = append(passes, worker.SettleNext(context.Background()))
		}
	})
	if !errors.Is(passes[0], outbound.ErrSettlementRefused) ||
		!strings.Contains(passes[0].Error(), injectedRefusal) ||
		!strings.Contains(passes[0].Error(), refusedID.String()) {
		t.Fatalf("the first pass = %v, want the oldest payout's refusal", passes[0])
	}
	if passes[1] != nil {
		t.Fatalf("the second pass = %v, want the later payout settled", passes[1])
	}
	state := func(id interface{ String() string }) string {
		return f.scalar(t, `
			SELECT w.status || '/' || COALESCE(w.last_error, '-') || '/holds=' ||
			       (SELECT count(*) FROM withdrawal_reservations r WHERE r.withdrawal_id = w.id AND r.status = 'active')
			  FROM withdrawals AS w WHERE w.id = ?`, id.String())
	}
	if got := state(laterID); got != "confirmed/-/holds=0" {
		t.Fatalf("the payout behind the refused one is %s, want confirmed/-/holds=0", got)
	}
	if got := state(refusedID); got != "broadcast/"+outbound.SettlementRefusedCode+"/holds=2" {
		t.Fatalf("the refused payout is %s, want broadcast, recorded as refused, holds intact", got)
	}
}
