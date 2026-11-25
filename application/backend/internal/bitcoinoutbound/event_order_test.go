package bitcoinoutbound

import (
	"context"
	"slices"
	"testing"
	"time"

	"fiatless/internal/testutil"
)

// Confirming and confirmed share the settlement's transaction; a merchant must still end at confirmed.
func TestABitcoinPayoutSettledInOneStepEndsConfirmedInEveryDeliveryOrder(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	prepared, err := f.store.PrepareSignedTransaction(context.Background(), f.claim(t).Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, time.Minute,
		func(context.Context, []byte) (SendOutcome, string, error) { return SendAccepted, "node-1", nil }); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	f.observeSpend(t, prepared.TxID, []string{"0x" + nonPalindromicTxID + ":0"})
	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got := f.scalar(t, `SELECT string_agg(event_type, ',' ORDER BY created_at) FROM outbox_events
		WHERE aggregate_id = ?::text AND event_type IN ('withdrawal.confirming', 'withdrawal.confirmed')`,
		f.withdrawalID); got != "withdrawal.confirming,withdrawal.confirmed" {
		t.Fatalf("premise: the settlement wrote %s, want confirming and then confirmed", got)
	}
	want := []string{"withdrawal.confirmed/confirmed"}
	if got := testutil.MerchantEndStates(t, f.db, "withdrawal", f.withdrawalID.String()); !slices.Equal(got, want) {
		t.Fatalf("a merchant applying the docs' rule ends at %v, want only %v", got, want)
	}
}
