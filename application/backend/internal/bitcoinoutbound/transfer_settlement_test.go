package bitcoinoutbound

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

func (f *outboundFixture) trySettleAsRuntime(t *testing.T) error {
	t.Helper()
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, storeErr := NewStore(runtime)
		if storeErr != nil {
			t.Fatal(storeErr)
		}
		err = store.SettleNext(context.Background(), "settler-1")
	})
	return err
}

// A Bitcoin payout pays by an output of its amount to its destination. A spend of its coins that pays none is refused
// every pass, holds kept, until an operator rules; the lane then settles it as ruled.
func TestABitcoinPayoutSettlesOnlyOnAnOutputOfItsAmountToItsDestination(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ outcome, want string }{
		{"delivered", "confirmed/-: - holds=network_fee:consumed,principal:consumed " +
			"postings=network_fee:0.0000156,principal:0.005 events=payout.confirmed"},
		{"failed", "failed/protocol_execution_failed: an operator ruled that the transaction did not deliver the payout " +
			"holds=network_fee:consumed,principal:released postings=network_fee:0.0000156 events=payout.failed"},
	} {
		t.Run(test.outcome, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.credited = "0"
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			execution := f.claim(t)
			prepared, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer, f.request())
			if err != nil {
				t.Fatalf("prepare: %v", err)
			}
			outpoints := f.spentOutpoints(t, prepared.CoinReservationID)
			if _, err := f.store.Broadcast(context.Background(), prepared, 0,
				func(context.Context, []byte) (SendOutcome, string, error) {
					return SendAccepted, "node-1", nil
				}); err != nil {
				t.Fatalf("broadcast: %v", err)
			}
			f.observeSpend(t, prepared.TxID, outpoints)

			for pass := 0; pass < 2; pass++ {
				err := f.trySettleAsRuntime(t)
				if !errors.Is(err, outbound.ErrSettlementRefused) ||
					!strings.Contains(err.Error(), "Bitcoin principal settlement requires exact canonical paired transfer effects") {
					t.Fatalf("pass %d = %v, want the principal refused", pass, err)
				}
			}
			testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				if _, err := ops.RuleSettlement(context.Background(), runtime, ops.RuleSettlementRequest{
					WithdrawalID: f.withdrawalID, Outcome: test.outcome, Operator: "operator@example.test",
					Reason: "the node's decoded transaction lists its outputs",
				}); err != nil {
					t.Fatalf("rule: %v", err)
				}
			})
			if err := f.trySettleAsRuntime(t); err != nil {
				t.Fatalf("settle as ruled: %v", err)
			}
			if got := f.scalar(t, `
				SELECT w.status || '/' || COALESCE(w.failure_code, '-') || ': ' || COALESCE(w.failure_message, '-') ||
				       ' holds=' || (SELECT string_agg(purpose || ':' || status, ',' ORDER BY purpose)
				                       FROM withdrawal_reservations WHERE withdrawal_id = w.id) ||
				       ' postings=' || COALESCE((SELECT string_agg(role || ':' || trim_scale(amount)::text, ','
				                                                   ORDER BY role)
				                                   FROM ledger_postings WHERE withdrawal_id = w.id), '-') ||
				       ' events=' || COALESCE((SELECT string_agg(event_type, ',' ORDER BY event_type) FROM outbox_events
				                                WHERE aggregate_id = w.id::text
				                                  AND event_type IN ('payout.confirmed', 'payout.failed')), '-')
				  FROM withdrawals AS w WHERE w.id = ?`, f.withdrawalID); got != test.want {
				t.Fatalf("the ruled payout is\n%s\nwant\n%s", got, test.want)
			}
		})
	}
}
