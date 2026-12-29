package tronoutbound

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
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
	_, err := opstest.Fail(t, f.db, token.withdrawalID)
	opstest.RequireRefusal(t, err, ops.PayoutSendMayLand, "before settlement read the landing")
	for pass := range 2 {
		if err := f.trySettle(t); !errors.Is(err, outbound.ErrSettlementRefused) ||
			!errors.Is(err, outbound.ErrShortfallUnnamed) {
			t.Fatalf("pass %d = %v, want the unnamed shortfall refused", pass, err)
		}
	}
	if got := f.text(t, settledTokenPayout, token.withdrawalID); got !=
		"broadcast/- holds=network_fee:active,principal:active postings=- events=-" {
		t.Fatalf("the refused payout is %s, want it untouched", got)
	}
	// Then paid by hand: the refusal names the payout's own transaction, which decides.
	byHand := strings.Repeat("ab", 32)
	testutil.RecordPaymentByHand(t, f.db, token.withdrawalID, byHand, 1000, 1_100_000, 0)
	own := f.text(t, `SELECT tx_hash FROM signed_transaction_intents WHERE withdrawal_id = ?`, token.withdrawalID)
	for _, other := range []string{byHand, strings.Repeat("cd", 32)} { // the second one was never seen
		_, err = opstest.PaidBy(t, f.db, token.withdrawalID, other)
		opstest.RequireRefusal(t, err, ops.PaidByOwnUnclear, "another hash over a landing that waits for a ruling")
		if !strings.Contains(err.Error(), own) {
			t.Fatalf("the refusal %q does not name the payout's own transaction %s", err, own)
		}
	}
	opstest.Rule(t, f.db, token.withdrawalID, "delivered")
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

// The schema takes a ruling only on what the chain left undecided, on a payout whose settlement was refused, over a
// transaction that payout signed, and the buttons rule on nothing else.
func TestARulingIsTakenOnlyOnARefusedPayoutTheChainLeftUndecided(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	token, _ := f.refusalFixture(t)
	txID := f.landTokenPayoutCrediting(t, token, "7.5")
	rule := func(txID uuid.UUID) (err error) {
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			err = runtime.Transaction(func(tx *gorm.DB) error {
				audit := uuid.New()
				mustExec(t, tx, `INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
					VALUES (?, 'admin_user', 'owner@example.test', 'withdrawal.settlement_ruled', 'withdrawal', ?, clock_timestamp())`,
					audit, token.withdrawalID.String())
				return tx.Exec(`INSERT INTO withdrawal_settlement_rulings (
						withdrawal_id, blockchain_id, chain_transaction_id, outcome, audit_event_id)
					VALUES (?, ?, ?, 'failed', ?)`, token.withdrawalID, f.blockchainID, txID, audit).Error
			})
		})
		return err
	}
	refused := func(when string) {
		t.Helper()
		_, err := opstest.Fail(t, f.db, token.withdrawalID)
		opstest.RequireRefusal(t, err, ops.PayoutSendMayLand, when)
		_, err = opstest.PaidBy(t, f.db, token.withdrawalID, f.text(t, `SELECT tx_hash FROM chain_transactions WHERE id = ?`, txID))
		opstest.RequireRefusal(t, err, ops.PaidByOwnSend, when)
	}
	const notItsOwn = "a settlement ruling needs a refused payout's own landed transaction and its audit event"
	requireRefusal(t, rule(txID), notItsOwn)
	refused("before settlement refused it")

	// As a refusal leaves it, though this transfer is whole.
	mustExec(t, f.db, `UPDATE withdrawals SET last_error = ?, last_error_at = now() WHERE id = ?`,
		outbound.SettlementRefusedCode, token.withdrawalID)
	requireRefusal(t, rule(txID), "the chain settles this payout by itself; a ruling decides only a short or unclear transfer")
	refused("over a whole transfer")
	// The payment of another payout of the token leaves this one undecided, and is not its own.
	byHand := testutil.RecordPaymentByHand(t, f.db, f.seedPayout(t, token.assetID, "2.5"), strings.Repeat("ab", 32), 1000,
		1_100_000, 0)
	requireRefusal(t, rule(byHand), notItsOwn)
	if err := f.trySettle(t); err != nil {
		t.Fatalf("the whole transfer settles by itself: %v", err)
	}
}
