package tronoutbound

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// What a TRC-20 payout burned in the round 12b probes.
const tokenFeeSun = 345_000 + 300_000

// status/failure holds=purpose:status... postings=role:amount... events=terminal events
const settledTokenPayout = `
	SELECT w.status || '/' || COALESCE(w.failure_code, '-') ||
	       ' holds=' || (SELECT string_agg(purpose || ':' || status, ',' ORDER BY purpose)
	                       FROM withdrawal_reservations WHERE withdrawal_id = w.id) ||
	       ' postings=' || COALESCE((SELECT string_agg(role || ':' || trim_scale(amount)::text, ',' ORDER BY role)
	                                   FROM ledger_postings WHERE withdrawal_id = w.id), '-') ||
	       ' events=' || COALESCE((SELECT string_agg(event_type, ',' ORDER BY event_type) FROM outbox_events
	                                WHERE aggregate_id = w.id::text
	                                  AND event_type IN ('payout.confirmed', 'payout.failed')), '-')
	  FROM withdrawals AS w WHERE w.id = ?`

// The token payout sent and landed, the treasury debited its 7.5 and the destination credited credited.
func (f adoptionFixture) landTokenPayoutCrediting(t *testing.T, token trc20Payout, credited string) uuid.UUID {
	t.Helper()
	f.runShipped(t, &treasuryNode{trx: plentySun, tokens: plentySun}, 1)
	txHash := f.text(t, `SELECT tx_hash FROM signed_transaction_intents WHERE withdrawal_id = ?`, token.withdrawalID)
	f.observe(t, txHash, tokenFeeSun, true, false)
	txID := uuid.MustParse(f.text(t, `SELECT id::text FROM chain_transactions WHERE tx_hash = ?`, txHash))
	testutil.RecordShortPayoutTransfer(t, f.db, txID, credited)
	return txID
}

func (f adoptionFixture) trySettle(t *testing.T) error {
	t.Helper()
	var err error
	f.shippedWorker(t, &treasuryNode{}, func(worker *Worker) { err = worker.SettleNext(context.Background()) })
	return err
}

func (f adoptionFixture) rule(t *testing.T, withdrawalID uuid.UUID, outcome string) (ops.RuledSettlement, error) {
	t.Helper()
	var (
		ruled ops.RuledSettlement
		err   error
	)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		ruled, err = ops.RuleSettlement(context.Background(), runtime, ops.RuleSettlementRequest{
			WithdrawalID: withdrawalID, Outcome: outcome, Operator: "operator@example.test",
			Reason: "the token's Transfer logs, read on Tronscan",
		})
	})
	return ruled, err
}

// A fee-on-transfer TRC-20: the treasury paid the 7.5 and the destination got 7.4. The payout is delivered at what the
// treasury paid, and an incident at the treasury names the 0.1 the destination lacks.
func TestATRC20ThatSkimsInTransitPaysThePayoutBesideAnIncident(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	token, _ := f.refusalFixture(t)
	txID := f.landTokenPayoutCrediting(t, token, "7.4")
	if err := f.trySettle(t); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got := f.text(t, settledTokenPayout, token.withdrawalID); got != "confirmed/- "+
		"holds=network_fee:consumed,principal:consumed postings=network_fee:0.645,principal:7.5 events=payout.confirmed" {
		t.Fatalf("the payout is %s", got)
	}
	if got, want := f.text(t, `
		SELECT string_agg(incident.kind || ' ' || trim_scale(incident.amount)::text || ' at ' || wallet.address, ',')
		  FROM treasury_incidents AS incident JOIN wallets AS wallet ON wallet.id = incident.wallet_id
		 WHERE incident.chain_transaction_id = ?`, txID), "transfer_shortfall -0.1 at "+f.signer.Address(); got != want {
		t.Fatalf("incidents = %q, want %q", got, want)
	}
}

// With no wallets row at the treasury the shortfall names nobody: refused, holds kept, until an operator rules it
// delivered, which stands in for the incident.
func TestAShortfallNoWalletOfOursCanNameSettlesOnlyAsRuled(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	token := f.seedTRC20Payout(t)
	f.park(t, f.withdrawalID)
	f.recordCustody(t, token)
	f.landTokenPayoutCrediting(t, token, "7.4")
	for pass := 0; pass < 2; pass++ {
		if err := f.trySettle(t); !errors.Is(err, outbound.ErrSettlementRefused) ||
			!errors.Is(err, outbound.ErrShortfallUnnamed) {
			t.Fatalf("pass %d = %v, want the unnamed shortfall refused", pass, err)
		}
	}
	if got := f.text(t, settledTokenPayout, token.withdrawalID); got !=
		"broadcast/- holds=network_fee:active,principal:active postings=- events=-" {
		t.Fatalf("the refused payout is %s, want it untouched", got)
	}
	ruled, err := f.rule(t, token.withdrawalID, "delivered")
	if err != nil || ruled.Movement != "short" {
		t.Fatalf("rule = %+v, %v; want the short transfer ruled", ruled, err)
	}
	if err := f.trySettle(t); err != nil {
		t.Fatalf("settle as ruled: %v", err)
	}
	if got := f.text(t, settledTokenPayout, token.withdrawalID); got != "confirmed/- "+
		"holds=network_fee:consumed,principal:consumed postings=network_fee:0.645,principal:7.5 events=payout.confirmed" {
		t.Fatalf("the ruled payout is %s", got)
	}
}

func requireRefusal(t *testing.T, err error, message string) {
	t.Helper()
	var refusal *pgconn.PgError
	if !errors.As(err, &refusal) || refusal.Code != "23514" || !strings.Contains(refusal.Message, message) {
		t.Fatalf("ruling = %v, want 23514 %q", err, message)
	}
}

// A ruling decides only what the chain left undecided, on a payout whose settlement was refused, and leaves no audit
// event when it is refused. As the role the CLI runs as.
func TestTheSettlementDoorRulesOnlyARefusedPayoutTheChainLeftUndecided(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	token, _ := f.refusalFixture(t)
	f.landTokenPayoutCrediting(t, token, "7.5")

	_, err := f.rule(t, token.withdrawalID, "failed")
	requireRefusal(t, err, "a settlement ruling needs a refused payout's own landed transaction and its audit event")

	// As a refusal leaves it, though this transfer is whole.
	mustExec(t, f.db, `UPDATE withdrawals SET last_error = ?, last_error_at = now() WHERE id = ?`,
		outbound.SettlementRefusedCode, token.withdrawalID)
	_, err = f.rule(t, token.withdrawalID, "failed")
	requireRefusal(t, err, "the chain settles this payout by itself; a ruling decides only a short or unclear transfer")

	if _, err := f.rule(t, f.withdrawalID, "delivered"); !errors.Is(err, ops.ErrNoLandedPayout) {
		t.Fatalf("a payout with no transaction ruled = %v, want ErrNoLandedPayout", err)
	}
	for _, request := range []ops.RuleSettlementRequest{
		{WithdrawalID: token.withdrawalID, Outcome: "paid", Operator: "operator", Reason: "why"},
		{WithdrawalID: token.withdrawalID, Outcome: "delivered", Operator: " ", Reason: "why"},
		{WithdrawalID: token.withdrawalID, Outcome: "delivered", Operator: "operator", Reason: "line\nbreak"},
	} {
		if _, err := ops.RuleSettlement(context.Background(), f.db, request); !errors.Is(err, ops.ErrInvalidSettlementRuling) {
			t.Fatalf("%+v = %v, want ErrInvalidSettlementRuling", request, err)
		}
	}
	if got := f.text(t, `
		SELECT (SELECT count(*) FROM audit_events WHERE action = 'withdrawal.settlement_ruled') || '/' ||
		       (SELECT count(*) FROM withdrawal_settlement_rulings)`); got != "0/0" {
		t.Fatalf("audit events/rulings = %s after refusals, want none", got)
	}
	if err := f.trySettle(t); err != nil {
		t.Fatalf("the whole transfer settles by itself: %v", err)
	}
}
