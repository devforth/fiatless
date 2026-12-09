package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// As the lane does after the same refusal Threshold times in a row.
func (f *outboundFixture) setAside(t *testing.T, withdrawalID uuid.UUID) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for range quarantine.Threshold {
			if err := quarantine.Fail(runtime, quarantine.Item{
				Lane: quarantine.Payout, ID: withdrawalID, BlockchainID: f.blockchainID,
			}, "payout_claim_refused"); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// Before, a ruling on a set-aside payout settled nothing and its case stayed listed until Retry; the ruling now ends
// the case, so the next pass settles it as ruled.
func TestARulingOnASetAsidePayoutSettlesItOnTheNextPass(t *testing.T) {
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
		func(context.Context, []byte) (SendOutcome, string, error) { return SendAccepted, "node-1", nil }); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	f.observeSpend(t, prepared.TxID, outpoints)
	for pass := 1; pass <= quarantine.Threshold; pass++ {
		if err := f.trySettleAsRuntime(t); !errors.Is(err, outbound.ErrSettlementRefused) {
			t.Fatalf("pass %d = %v, want the unclear transfer refused", pass, err)
		}
	}
	if got := testutil.SetAsideState(t, f.db, quarantine.Payout, f.withdrawalID); got !=
		fmt.Sprintf("operator_attention/%d/%s SQLSTATE 23514", quarantine.Threshold, outbound.SettlementRefusedCode) {
		t.Fatalf("the refused payout is %s", got)
	}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if _, err := ops.RuleSettlement(context.Background(), runtime, ops.RuleSettlementRequest{
			WithdrawalID: f.withdrawalID, Outcome: "delivered", Operator: "operator@example.test",
			Reason: "the node's decoded transaction lists its outputs",
		}); err != nil {
			t.Fatalf("rule: %v", err)
		}
	})
	if got := testutil.SetAsideState(t, f.db, quarantine.Payout, f.withdrawalID); got != "none" {
		t.Fatalf("the ruled payout is still set aside: %s", got)
	}
	if err := f.trySettleAsRuntime(t); err != nil {
		t.Fatalf("the pass after the ruling: %v", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "confirmed" {
		t.Fatalf("the ruled payout is %s, want confirmed", got)
	}
}

// A Bitcoin transaction never expires: a payout that signed one is never failed by the door, set aside or overdue.
func TestThePayoutDoorNeverFailsABitcoinPayoutThatSigned(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	// The node refused it: queued again with its coins and holds, its bytes still spendable.
	if _, err := f.store.Broadcast(context.Background(), prepared, time.Minute,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendRejected, "", errors.New("min relay fee not met")
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	f.setAside(t, f.withdrawalID)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		_, err := ops.FailPayout(context.Background(), runtime, ops.FailPayoutRequest{
			WithdrawalID: f.withdrawalID, Operator: "operator@example.test", Reason: "the node keeps refusing it",
		})
		var refusal *ops.FailPayoutRefusal
		if !errors.As(err, &refusal) || refusal.Code != ops.FailPayoutSendMayLand {
			t.Fatalf("door = %v, want %s", err, ops.FailPayoutSendMayLand)
		}
	})
	if got := f.scalar(t, `
		SELECT w.status || ' holds=' || (SELECT count(*) FROM withdrawal_reservations
		                                  WHERE withdrawal_id = w.id AND status = 'active') ||
		       ' coins=' || (SELECT string_agg(status, ',') FROM bitcoin_utxos WHERE blockchain_id = w.blockchain_id)
		  FROM withdrawals AS w WHERE w.id = ?`, f.withdrawalID); got != "queued holds=2 coins=reserved" {
		t.Fatalf("the refused door left %s, want it untouched", got)
	}
}
