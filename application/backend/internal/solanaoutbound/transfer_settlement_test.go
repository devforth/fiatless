package solanaoutbound

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Signed and accepted; returns the landed hash and fee.
func (f *fixture) sendAccepted(t *testing.T, request SigningRequest) (string, int64) {
	t.Helper()
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer, request)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendAccepted, "sig", nil
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	return prepared.TxHash, prepared.FeeLamports
}

func (f *fixture) settleAsRuntime(t *testing.T) error {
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

// status/failure: message holds=purpose:status... postings=role:amount... events=terminal events
const settledPayout = `
	SELECT w.status || '/' || COALESCE(w.failure_code, '-') || ': ' || COALESCE(w.failure_message, '-') ||
	       ' holds=' || (SELECT string_agg(purpose || ':' || status || COALESCE(':' || release_reason_code, ''), ','
	                                       ORDER BY purpose) FROM withdrawal_reservations WHERE withdrawal_id = w.id) ||
	       ' postings=' || COALESCE((SELECT string_agg(role || ':' || trim_scale(amount)::text, ',' ORDER BY role)
	                                   FROM ledger_postings WHERE withdrawal_id = w.id), '-') ||
	       ' events=' || COALESCE((SELECT string_agg(event_type, ',' ORDER BY event_type) FROM outbox_events
	                                WHERE aggregate_id = w.id::text
	                                  AND event_type IN ('payout.confirmed', 'payout.failed')), '-')
	  FROM withdrawals AS w WHERE w.id = ?`

// A success that moved none of the payout's asset failed: its principal goes back and its fee posts, in SOL and SPL.
func TestASolanaSuccessThatMovedNoneOfItsAssetFails(t *testing.T) {
	for _, test := range []struct {
		name    string
		fixture func(t *testing.T) *fixture
		request func(f *fixture) SigningRequest
	}{
		{"SOL", newFixture, func(f *fixture) SigningRequest { return f.request(100_000, 100_100) }},
		{"SPL", newSPLFixture, func(f *fixture) SigningRequest { return f.splRequest(100_000, 100_100, 0) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := test.fixture(t)
			txHash, fee := f.sendAccepted(t, test.request(f))
			f.observeVerdict(t, txHash, fee, true, false)
			if err := f.settleAsRuntime(t); err != nil {
				t.Fatalf("settle: %v", err)
			}
			want := "failed/protocol_execution_failed: the transaction succeeded but moved none of the payout's asset" +
				" holds=network_fee:consumed,principal:released:protocol_execution_failed" +
				" postings=network_fee:0.000005 events=payout.failed"
			if got := f.scalar(t, settledPayout, f.withdrawalID); got != want {
				t.Fatalf("the payout is\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// The treasury paid and nobody was credited: settlement is refused every pass, holds kept, until an operator rules.
func TestASolanaPayoutTheChainLeftUnclearSettlesOnlyAsRuled(t *testing.T) {
	f := newFixture(t)
	txHash, fee := f.sendAccepted(t, f.request(100_000, 100_100))
	f.observeVerdict(t, txHash, fee, true, false)
	testutil.RecordShortPayoutTransfer(t, f.db,
		uuid.MustParse(f.scalar(t, `SELECT id::text FROM chain_transactions WHERE tx_hash = ?`, txHash)), "0")
	for pass := 0; pass < 2; pass++ {
		err := f.settleAsRuntime(t)
		if !errors.Is(err, outbound.ErrSettlementRefused) ||
			!strings.Contains(err.Error(), "Solana principal settlement requires exact canonical paired transfer effects") {
			t.Fatalf("pass %d = %v, want the principal refused", pass, err)
		}
	}
	if got := f.scalar(t, settledPayout, f.withdrawalID); got !=
		"broadcast/-: - holds=network_fee:active,principal:active postings=- events=-" {
		t.Fatalf("the refused payout is %s, want it untouched", got)
	}

	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if _, err := ops.RuleSettlement(context.Background(), runtime, ops.RuleSettlementRequest{
			WithdrawalID: f.withdrawalID, Outcome: "delivered", Operator: "operator@example.test",
			Reason: "the destination's balance history shows the lamports",
		}); err != nil {
			t.Fatalf("rule: %v", err)
		}
	})
	if err := f.settleAsRuntime(t); err != nil {
		t.Fatalf("settle as ruled: %v", err)
	}
	if got := f.scalar(t, settledPayout, f.withdrawalID); got != "confirmed/-: - "+
		"holds=network_fee:consumed,principal:consumed postings=network_fee:0.000005,principal:2.5 events=payout.confirmed" {
		t.Fatalf("the ruled payout is %s", got)
	}
}

// A decoder that did not list the token cannot show that none of it moved: such a success is not read as a failure.
func TestASuccessDecodedBeforeItsTokenWasListedIsNotReadAsMovingNothing(t *testing.T) {
	f := newSPLFixture(t)
	f.scannedRevision = 1
	txHash, fee := f.sendAccepted(t, f.splRequest(100_000, 100_100, 0))
	f.observeVerdict(t, txHash, fee, true, false)
	if err := f.settleAsRuntime(t); !errors.Is(err, outbound.ErrSettlementRefused) ||
		!strings.Contains(err.Error(), "Solana principal settlement requires exact canonical paired transfer effects") {
		t.Fatalf("settle = %v, want the principal refused, not the payout failed", err)
	}
	if got := f.scalar(t, settledPayout, f.withdrawalID); got !=
		"broadcast/-: - holds=network_fee:active,principal:active postings=- events=-" {
		t.Fatalf("the payout is %s, want it untouched", got)
	}
}
