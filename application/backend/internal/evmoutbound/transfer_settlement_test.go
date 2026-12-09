package evmoutbound

import (
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// The lane as the role it runs as.
func settleAsRuntime(t *testing.T, fixture canonicalSettlementFixture) (CanonicalSettlementResult, error) {
	t.Helper()
	var (
		result CanonicalSettlementResult
		err    error
	)
	testutil.WithPostgresRole(t, fixture.broadcast.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, storeErr := NewStore(runtime)
		if storeErr != nil {
			t.Fatal(storeErr)
		}
		result, err = store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement-worker")
	})
	return result, err
}

func payoutFailure(t *testing.T, fixture canonicalSettlementFixture) string {
	t.Helper()
	var failure string
	if err := fixture.broadcast.db.Raw(`
		SELECT COALESCE(failure_code, '-') || ': ' || COALESCE(failure_message, '-') FROM withdrawals WHERE id = ?`,
		fixture.broadcast.prepared.WithdrawalID).Scan(&failure).Error; err != nil {
		t.Fatal(err)
	}
	return failure
}

// An ERC-20 that returns false without reverting moved nothing: its payout fails, its principal goes back, its fee posts.
func TestAnERC20ThatReturnsFalseSettlesAsAProtocolFailure(t *testing.T) {
	t.Parallel()
	fixture := seedCanonicalSettlementFixture(t, models.ChainTransactionStateConfirmed, true, false, true, testSignerAddress)
	result, err := settleAsRuntime(t, fixture)
	if err != nil || !result.Settled || result.Status != models.WithdrawalStatusFailed {
		t.Fatalf("settle = %+v, %v; want the payout failed by protocol", result, err)
	}
	assertCanonicalSettlementState(t, fixture, models.WithdrawalStatusFailed, 1, 1, 1, 1)
	if got := payoutFailure(t, fixture); got !=
		"protocol_execution_failed: the transaction succeeded but moved none of the payout's asset" {
		t.Fatalf("failure = %q", got)
	}
}

// A fee-on-transfer token: the treasury paid the amount, the destination got less. The payout is delivered at what the
// treasury paid, and a treasury incident names what the destination lacks.
func TestAnERC20ThatSkimsInTransitPaysThePayoutBesideAnIncident(t *testing.T) {
	t.Parallel()
	fixture := seedCanonicalSettlementFixture(t, models.ChainTransactionStateConfirmed, true, false, true, testSignerAddress)
	testutil.RecordShortPayoutTransfer(t, fixture.broadcast.db, fixture.transaction.ID, "1.2")
	treasury := seedTreasuryWallet(t, fixture.broadcast.db, fixture.transaction.BlockchainID)

	result, err := settleAsRuntime(t, fixture)
	if err != nil || !result.Settled || result.Status != models.WithdrawalStatusConfirmed {
		t.Fatalf("settle = %+v, %v; want the payout confirmed", result, err)
	}
	assertCanonicalSettlementState(t, fixture, models.WithdrawalStatusConfirmed, 2, 0, 2, 1)
	var incident string
	if err := fixture.broadcast.db.Raw(`
		SELECT string_agg(kind || ' ' || trim_scale(amount)::text || ' at ' || wallet_id::text, ',')
		  FROM treasury_incidents WHERE chain_transaction_id = ?`, fixture.transaction.ID).Scan(&incident).Error; err != nil {
		t.Fatal(err)
	}
	if want := "transfer_shortfall -0.05 at " + treasury.String(); incident != want {
		t.Fatalf("incidents = %q, want %q", incident, want)
	}
	var principal string
	if err := fixture.broadcast.db.Raw(`
		SELECT trim_scale(amount)::text FROM ledger_postings WHERE withdrawal_id = ? AND role = 'principal'`,
		fixture.broadcast.prepared.WithdrawalID).Scan(&principal).Error; err != nil {
		t.Fatal(err)
	}
	if principal != "1.25" {
		t.Fatalf("principal posting = %q, want the 1.25 the treasury paid", principal)
	}
}

// The treasury paid and nobody was credited: no settlement is right by itself, so it is refused, every pass, until an
// operator rules on the evidence; the lane then settles as ruled.
func TestAnERC20PayoutTheChainLeftUnclearSettlesOnlyAsRuled(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		outcome, failure                 string
		status                           models.WithdrawalStatus
		consumed, released, postings, ev int64
	}{
		{"delivered", "-: -", models.WithdrawalStatusConfirmed, 2, 0, 2, 1},
		{"failed", "protocol_execution_failed: an operator ruled that the transaction did not deliver the payout",
			models.WithdrawalStatusFailed, 1, 1, 1, 1},
	} {
		t.Run(test.outcome, func(t *testing.T) {
			fixture := seedCanonicalSettlementFixture(
				t, models.ChainTransactionStateConfirmed, true, false, true, testSignerAddress)
			testutil.RecordShortPayoutTransfer(t, fixture.broadcast.db, fixture.transaction.ID, "0")
			for pass := 0; pass < 2; pass++ {
				_, err := settleAsRuntime(t, fixture)
				if !errors.Is(err, outbound.ErrSettlementRefused) ||
					!strings.Contains(err.Error(), "EVM principal settlement requires exact canonical paired transfer effects") {
					t.Fatalf("pass %d = %v, want the principal refused", pass, err)
				}
			}
			assertCanonicalSettlementState(t, fixture, models.WithdrawalStatusBroadcast, 0, 0, 0, 0)

			testutil.WithPostgresRole(t, fixture.broadcast.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				ruled, err := ops.RuleSettlement(t.Context(), runtime, ops.RuleSettlementRequest{
					WithdrawalID: fixture.broadcast.prepared.WithdrawalID, Outcome: test.outcome,
					Operator: "operator@example.test", Reason: "the explorer shows the token's own ledger",
				})
				if err != nil || ruled.Movement != "unclear" || ruled.ChainTransactionID != fixture.transaction.ID {
					t.Fatalf("rule = %+v, %v; want the unclear transfer ruled", ruled, err)
				}
			})
			result, err := settleAsRuntime(t, fixture)
			if err != nil || !result.Settled || result.Status != test.status {
				t.Fatalf("settle = %+v, %v; want %s", result, err, test.status)
			}
			assertCanonicalSettlementState(t, fixture, test.status, test.consumed, test.released, test.postings, test.ev)
			if got := payoutFailure(t, fixture); got != test.failure {
				t.Fatalf("failure = %q, want %q", got, test.failure)
			}
		})
	}
}
