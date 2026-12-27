// Package opstest presses the console's money buttons as the console does: its own audit row first, then the
// door, as the role the API server runs as. Production code never imports it.
package opstest

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const reason = "read on the explorer"

// PaidBy presses "This transaction paid it".
func PaidBy(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, txHash string) (paid ops.PaidPayout, err error) {
	t.Helper()
	door := consoleDoor(t, db, "admin_console.withdrawals.paid_by", withdrawalID,
		map[string]any{"transaction": txHash, "reason": reason})
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		paid, err = ops.PayoutPaidBy(context.Background(), runtime, ops.PaidByRequest{
			WithdrawalID: withdrawalID, TxHash: txHash, ConsoleDoor: door})
	})
	return paid, err
}

// Fail presses "It was not paid", saying of each hash that it paid something else.
func Fail(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, notPaidBy ...string) (failed ops.FailedPayout, err error) {
	t.Helper()
	door := consoleDoor(t, db, "admin_console.withdrawals.fail", withdrawalID,
		map[string]any{"reason": reason, "checked_not_paid": true, "not_paid_by": append([]string{}, notPaidBy...)})
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		failed, err = ops.FailPayout(context.Background(), runtime, ops.FailPayoutRequest{
			WithdrawalID: withdrawalID, CheckedNotPaid: true, NotPaidBy: notPaidBy, ConsoleDoor: door})
	})
	return failed, err
}

// FillNonceGap presses "Fill empty nonce" on a payout or a gas top-up that waits above that nonce.
func FillNonceGap(
	t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, nonce uint64,
) (requested ops.RequestedNonceFill, err error) {
	t.Helper()
	empty := strconv.FormatUint(nonce, 10)
	door := consoleDoor(t, db, "admin_console.withdrawals.fill_nonce_gap", withdrawalID,
		map[string]any{"nonce": empty, "reason": reason})
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		requested, err = ops.FillNonceGap(context.Background(), runtime, ops.FillNonceGapRequest{
			WithdrawalID: withdrawalID, Nonce: empty, ConsoleDoor: door})
	})
	return requested, err
}

// ReverseGapCredit presses "Take back credit" on an alarm that counts excess above the chain.
func ReverseGapCredit(
	t *testing.T, db *gorm.DB, alarm, credit uuid.UUID, excess string,
) (reversed ops.ReversedGapCredit, err error) {
	t.Helper()
	door := consoleDoor(t, db, "admin_console.deposit_gaps.reverse_credit", alarm,
		map[string]any{"credit_id": credit.String(), "expected_excess": excess, "reason": reason})
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		reversed, err = ops.ReverseGapCredit(context.Background(), runtime, ops.ReverseGapCreditRequest{
			IncidentID: alarm, CreditID: credit, ExpectedExcess: excess, ConsoleDoor: door})
	})
	return reversed, err
}

func consoleDoor(t *testing.T, db *gorm.DB, action string, withdrawalID uuid.UUID, after map[string]any) ops.ConsoleDoor {
	t.Helper()
	return ops.ConsoleDoor{Operator: "operator:console", Reason: reason,
		ConsoleAuditEventID: testutil.ConsoleAuditEvent(t, db, action, "withdrawal", withdrawalID.String(), after)}
}

// Approve presses "Approve" on a payout that waits for one.
func Approve(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) {
	t.Helper()
	door := consoleDoor(t, db, "admin_console.withdrawals.approve", withdrawalID, map[string]any{"reason": reason})
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if _, err := ops.DecidePayout(context.Background(), runtime, ops.PayoutDecisionRequest{WithdrawalID: withdrawalID,
			Approve: true, Reason: reason, Operator: door.Operator, ConsoleAuditEventID: door.ConsoleAuditEventID}); err != nil {
			t.Fatalf("approve the payout: %v", err)
		}
	})
}

// RequireRefusal fails the test unless the door refused with this code.
func RequireRefusal(t *testing.T, err error, code, when string) {
	t.Helper()
	var refusal *ops.DoorRefusal
	if !errors.As(err, &refusal) || refusal.Code != code {
		t.Fatalf("%s: the door answered %v, want %s", when, err, code)
	}
}

// Rule says, by the button that says it, whether the payout's own landed transaction paid it: delivered or failed. The
// payout's lane then settles it.
func Rule(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, outcome string) {
	t.Helper()
	var status string
	var err error
	if outcome == "failed" {
		var failed ops.FailedPayout
		failed, err = Fail(t, db, withdrawalID)
		status = failed.Status
	} else {
		var landed string
		if err := db.Raw(`
			SELECT landed.tx_hash FROM signed_transaction_intents AS signed
			  JOIN chain_transactions AS landed
			    ON landed.blockchain_id = signed.blockchain_id AND landed.tx_hash = signed.tx_hash
			 WHERE signed.withdrawal_id = ?`, withdrawalID).Row().Scan(&landed); err != nil {
			t.Fatalf("read the payout's landed transaction: %v", err)
		}
		var paid ops.PaidPayout
		paid, err = PaidBy(t, db, withdrawalID, landed)
		status = paid.Status
	}
	if err != nil || status != "broadcast" && status != "confirming" {
		t.Fatalf("rule the payout %s: %q, %v; want it left to its lane", outcome, status, err)
	}
}

// AcceptedAsPaid requires what recovery-accept leaves of a payout the lost database paid after the backup: its transfer
// recorded, the payout waiting for a person, no claim even once approved, and the ledger of the lost database when a
// person ends it on that transfer.
func AcceptedAsPaid(t *testing.T, lost, db *gorm.DB, withdrawalID, paying uuid.UUID, claim func() error) {
	t.Helper()
	read := func(db *gorm.DB, query string, args ...any) string {
		t.Helper()
		var value string
		if err := db.Raw(query, args...).Row().Scan(&value); err != nil {
			t.Fatalf("read the payout: %v", err)
		}
		return value
	}
	if got := read(db, `SELECT payout.status || ' ' || (SELECT count(*) FROM treasury_incidents AS incident
		WHERE incident.chain_transaction_id = ? AND incident.kind = 'outside_outflow')
		FROM withdrawals AS payout WHERE payout.id = ?`, paying, withdrawalID); !strings.HasPrefix(got, "needs_approval ") ||
		strings.HasSuffix(got, " 0") {
		t.Fatalf("after recovery-accept the payout and its transfer's incidents are %s", got)
	}
	Approve(t, db, withdrawalID)
	if err := claim(); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("approved, the payout the lost database paid is claimed (%v): it would be sent again", err)
	}
	EndsOnATransferByHand(t, db, withdrawalID, paying, nil)
	const ledger = `SELECT string_agg(held, ',' ORDER BY held) FROM (
		SELECT chain_asset_id || ' ' || trim_scale(sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END)) AS held
		  FROM ledger_postings GROUP BY chain_asset_id) AS account`
	if was, is := read(lost, ledger), read(db, ledger); was != is {
		t.Fatalf("the restored ledger holds %s, the lost one %s, over the same chain", is, was)
	}
}

// EndsOnATransferByHand requires that a payout ends on a transaction it did not sign that paid it: refused while its own
// send can land, then confirmed once dies has proven it cannot (nil for a payout that never signed), with the ledger
// down by what the transaction took from the treasury, once, and nothing held. A reorg that takes the transaction then
// leaves it confirmed: the transaction may land again.
func EndsOnATransferByHand(t *testing.T, db *gorm.DB, withdrawalID, paying uuid.UUID, dies func()) {
	t.Helper()
	read := func(query string, args ...any) string {
		t.Helper()
		var value string
		if err := db.Raw(query, args...).Row().Scan(&value); err != nil {
			t.Fatalf("read the payout: %v", err)
		}
		return value
	}
	hash := read(`SELECT tx_hash FROM chain_transactions WHERE id = ?`, paying)
	if dies != nil {
		_, err := PaidBy(t, db, withdrawalID, hash)
		RequireRefusal(t, err, ops.PayoutSendMayLand, "This transaction paid it, while its own send can land")
		_, err = Fail(t, db, withdrawalID, hash)
		RequireRefusal(t, err, ops.PayoutSendMayLand, "It was not paid, while its own send can land")
		dies()
	}
	const ledger = `
		SELECT COALESCE(jsonb_object_agg(chain_asset_id, held)::text, '{}') FROM (
		    SELECT chain_asset_id, trim_scale(sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END)) AS held
		      FROM ledger_postings GROUP BY chain_asset_id) AS account`
	want := read(`
		SELECT jsonb_object_agg(chain_asset_id, held)::text FROM (
		    SELECT chain_asset_id, trim_scale(sum(amount)) AS held FROM (
		        SELECT chain_asset_id, CASE direction WHEN 'credit' THEN amount ELSE -amount END AS amount
		          FROM ledger_postings
		        UNION ALL
		        SELECT effect.chain_asset_id, effect.amount
		          FROM chain_events AS event
		          JOIN chain_effects AS effect ON effect.event_id = event.id
		          JOIN chain_signer_bindings AS signer ON signer.blockchain_id = effect.blockchain_id
		         WHERE event.chain_transaction_id = ? AND lower(effect.address) = lower(signer.main_address)) AS moved
		     GROUP BY chain_asset_id) AS account`, paying)
	if before := read(ledger); before == want {
		t.Fatal("premise: the transaction took nothing from the treasury")
	}
	paid, err := PaidBy(t, db, withdrawalID, hash)
	if err != nil || paid.Status != "confirmed" {
		t.Fatalf("This transaction paid it = %+v, %v", paid, err)
	}
	if got := read(ledger); got != want {
		t.Fatalf("the ledger holds %s, want %s", got, want)
	}
	if got := read(`
		SELECT status || ' on ' || tx_hash || ' holds=' ||
		       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = payout.id AND status = 'active') ||
		       ' cases=' || (SELECT count(*) FROM outbound_reconciliation_cases
		                      WHERE withdrawal_id = payout.id AND status NOT IN ('resolved', 'cancelled')) ||
		       ' told=' || (SELECT count(*) FROM outbox_events
		                     WHERE aggregate_id = payout.id::text AND event_type = 'payout.confirmed')
		  FROM withdrawals AS payout WHERE id = ?`, withdrawalID); got != "confirmed on "+hash+" holds=0 cases=0 told=1" {
		t.Fatalf("the payout is %s", got)
	}
	_, err = PaidBy(t, db, withdrawalID, hash)
	RequireRefusal(t, err, ops.PayoutEnded, "a second press")
	testutil.MustExec(t, db, `
		UPDATE chain_transactions
		   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL, inclusion_block_hash = NULL,
		       current_confirmation_count = 0, remaining_confirmation_count = required_confirmation_count,
		       progress_percent = 0, required_position = NULL, processed_position = NULL, scanner_stale = TRUE,
		       scanner_lag = NULL, confirmation_calculated_at = clock_timestamp(), reverted_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ?`, paying)
	_, err = Fail(t, db, withdrawalID, hash)
	RequireRefusal(t, err, ops.FailPayoutPaymentReorged, "It was not paid, once a reorg took the transaction")
	testutil.RequireRefusal(t, db.Exec(`
		UPDATE withdrawals
		   SET status = 'failed', failure_code = 'failed_by_operator', failure_message = 'by hand',
		       completed_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ?`, withdrawalID).Error, "55000", "terminal withdrawal is immutable",
		"fail a payout whose paying transaction may land again")
}
