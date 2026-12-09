package xrploutbound

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// status/failure: message holds=purpose:status... postings=role:amount... events=terminal events
const settledPayout = `
	SELECT w.status || '/' || COALESCE(w.failure_code, '-') || ': ' || COALESCE(w.failure_message, '-') ||
	       ' holds=' || (SELECT string_agg(purpose || ':' || status, ',' ORDER BY purpose)
	                       FROM withdrawal_reservations WHERE withdrawal_id = w.id) ||
	       ' postings=' || COALESCE((SELECT string_agg(role || ':' || trim_scale(amount)::text, ',' ORDER BY role)
	                                   FROM ledger_postings WHERE withdrawal_id = w.id), '-') ||
	       ' events=' || COALESCE((SELECT string_agg(event_type, ',' ORDER BY event_type) FROM outbox_events
	                                WHERE aggregate_id = w.id::text
	                                  AND event_type IN ('payout.confirmed', 'payout.failed')), '-')
	  FROM withdrawals AS w WHERE w.id = ?`

func (f *fixture) settleAsRuntime(t *testing.T) error {
	t.Helper()
	var err error
	f.asRuntime(t, &issuedNode{}, func(store *Store, _ *Worker) {
		err = store.SettleNext(context.Background(), "settler-1")
	})
	return err
}

// XRPL paper has no line at its issuer, so a payout whose issuer is a side moves one line: the treasury that issues
// the currency mints it to the destination, and a payout to the issuer redeems it from the treasury's line. That one
// side of the amount is the payout's whole transfer.
func TestAnXRPLPayoutWhoseIssuerIsASideSettlesOnItsOneLine(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, issuer, moved string
	}{
		{"the treasury issues", treasuryAddress, destinationAddress + " " + exactIssuedAmount},
		{"the destination issues", destinationAddress, treasuryAddress + " -" + exactIssuedAmount},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newIssuedFixtureOf(t, test.issuer, false)
			node := &issuedNode{
				account: AccountState{Sequence: 7, ValidatedLedger: 900, BalanceDrops: 50_000_000, OwnerCount: 1},
				line: TrustLine{
					Present: true, Balance: exactIssuedAmount, Limit: "20000000000000000",
					Authorized: true, ObservedLedger: 900,
				},
			}
			f.asRuntime(t, node, func(_ *Store, worker *Worker) {
				if err := worker.ProcessNext(context.Background()); err != nil {
					t.Fatalf("send: %v", err)
				}
			})
			txHash := f.scalar(t, `SELECT tx_hash FROM signed_transaction_intents WHERE withdrawal_id = ?`, f.withdrawalID)
			f.observeInclusion(t, txHash, testFeeDrops)
			if got := f.scalar(t, `
				SELECT string_agg(effect.address || ' ' || trim_scale(effect.amount)::text, ',')
				  FROM chain_effects AS effect JOIN chain_events AS event ON event.id = effect.event_id
				 WHERE event.tx_id = ? AND effect.chain_asset_id = ?`, txHash, f.issuedAssetID); got != test.moved {
				t.Fatalf("premise: the paper moved %q, want only %q", got, test.moved)
			}

			if err := f.settleAsRuntime(t); err != nil {
				t.Fatalf("settle: %v", err)
			}
			if got := f.scalar(t, settledPayout, f.withdrawalID); got != "confirmed/-: - "+
				"holds=network_fee:consumed,principal:consumed postings=network_fee:0.000012,principal:"+
				exactIssuedAmount+" events=payout.confirmed" {
				t.Fatalf("the payout is %s", got)
			}
		})
	}
}

// The treasury paid and the destination got nothing: refused every pass, holds kept, until an operator rules it failed;
// then the principal goes back and the fee posts.
func TestAnXRPPayoutTheChainLeftUnclearFailsOnlyAsRuled(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.credited = "0"
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, time.Second,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendAccepted, "rippled-1", nil
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	f.observeInclusion(t, prepared.TxHash, prepared.FeeDrops)
	for pass := 0; pass < 2; pass++ {
		err := f.settleAsRuntime(t)
		if !errors.Is(err, outbound.ErrSettlementRefused) ||
			!strings.Contains(err.Error(), "XRPL principal settlement requires exact canonical paired transfer effects") {
			t.Fatalf("pass %d = %v, want the principal refused", pass, err)
		}
	}
	if got := f.scalar(t, settledPayout, f.withdrawalID); got !=
		"broadcast/-: - holds=network_fee:active,principal:active postings=- events=-" {
		t.Fatalf("the refused payout is %s, want it untouched", got)
	}

	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if _, err := ops.RuleSettlement(context.Background(), runtime, ops.RuleSettlementRequest{
			WithdrawalID: f.withdrawalID, Outcome: "failed", Operator: "operator@example.test",
			Reason: "the destination's account_tx shows no payment",
		}); err != nil {
			t.Fatalf("rule: %v", err)
		}
	})
	if err := f.settleAsRuntime(t); err != nil {
		t.Fatalf("settle as ruled: %v", err)
	}
	if got := f.scalar(t, settledPayout, f.withdrawalID); got != "failed/protocol_execution_failed: "+
		"an operator ruled that the transaction did not deliver the payout "+
		"holds=network_fee:consumed,principal:released postings=network_fee:0.000012 events=payout.failed" {
		t.Fatalf("the ruled payout is %s", got)
	}
}
