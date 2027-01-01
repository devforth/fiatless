package ops

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/withdrawalreaper"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A rollback takes the transfer that paid a queued payout off the chain. The transfer can land again, so the payout
// still waits for a person: no claim, the merchant reads needs_operator, and the console still names the transfer.
func TestAPayoutARolledBackTransferPaidStillWaitsForAPerson(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"outside_outflow", "reserved_input_spent", "failed_payout_landed"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newRecoveryFixture(t)
			transfer := f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0)
			f.incident(t, transfer, kind)
			if lease, err := f.claim(t); !errors.Is(err, outbound.ErrNoWork) {
				t.Fatalf("premise: the lane claimed %v (%v) while the transfer stood", lease.WithdrawalID, err)
			}
			f.reorgOut(t, transfer)
			if got := f.waitingReason(t, f.payout); got != "needs_operator" {
				t.Errorf("the merchant reads waiting_reason %q, want needs_operator", got)
			}
			if got := f.scalar(t, `SELECT count(*) FROM payout_held_by(?) WHERE tx_hash = ?`, f.payout, paidHash); got != "1" {
				t.Errorf("payout_held_by names the transfer %s times, want 1", got)
			}
			lease, err := f.claim(t)
			if errors.Is(err, outbound.ErrNoWork) {
				return
			}
			t.Errorf("the lane claimed payout %v (%v) though the transfer that paid it can land again", lease.WithdrawalID, err)
			// The second payment: the transfer is back and confirmed while the payout is being signed.
			f.landAgain(t, transfer)
			if got := f.scalar(t, `SELECT status || ' paid=' || transaction_pays_payout(id, ?) FROM withdrawals WHERE id = ?`,
				transfer, f.payout); got != "queued paid=true" {
				t.Errorf("the transfer landed again and the payout is %q, want it queued", got)
			}
		})
	}
}

// The approval door ends in the same claim, and Reject must still name the transfer: a rejected payout is one its
// merchant repeats.
func TestARolledBackTransferStillHoldsTheApprovalDoors(t *testing.T) {
	t.Parallel()
	seed := func(t *testing.T) (*recoveryFixture, uuid.UUID) {
		f := newRecoveryFixture(t)
		testutil.MustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() + interval '1 day' WHERE id = ?`,
			f.payout)
		transfer := f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0)
		f.incident(t, transfer, "outside_outflow")
		payout := f.awaitingApproval(t, "2.5")
		var refusal *DoorRefusal
		if _, err := f.reject(t, payout); !errors.As(err, &refusal) || refusal.Code != FailPayoutPaidAfterThePoint {
			t.Fatalf("premise: Reject answered %v, want %s", err, FailPayoutPaidAfterThePoint)
		}
		f.reorgOut(t, transfer)
		return f, payout
	}
	t.Run("approve", func(t *testing.T) {
		t.Parallel()
		f, payout := seed(t)
		if err := f.approve(t, payout); err != nil {
			t.Fatal(err)
		}
		if lease, err := f.claim(t); !errors.Is(err, outbound.ErrNoWork) {
			t.Fatalf("approved, the lane claimed %v (%v), want it held", lease.WithdrawalID, err)
		}
	})
	t.Run("reject", func(t *testing.T) {
		t.Parallel()
		f, payout := seed(t)
		var refusal *DoorRefusal
		if _, err := f.reject(t, payout); !errors.As(err, &refusal) || refusal.Code != FailPayoutPaidAfterThePoint {
			t.Fatalf("Reject answered %v, want %s: its merchant would be told to pay again", err, FailPayoutPaidAfterThePoint)
		}
	})
}

// The answers a person gave stand through the rollback: the payout goes out.
func TestAnAnsweredTransferHoldsNothingAfterARollback(t *testing.T) {
	t.Parallel()
	for name, answer := range map[string]func(*testing.T, *recoveryFixture, uuid.UUID) error{
		"it paid no payout": func(t *testing.T, f *recoveryFixture, incident uuid.UUID) error {
			return f.acknowledge(t, incident, true)
		},
		"send anyway": func(t *testing.T, f *recoveryFixture, _ uuid.UUID) error {
			_, err := f.releaseRepeat(t, f.payout)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRecoveryFixture(t)
			transfer := f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0)
			if err := answer(t, f, f.incident(t, transfer, "outside_outflow")); err != nil {
				t.Fatal(err)
			}
			f.reorgOut(t, transfer)
			if lease, err := f.claim(t); err != nil || lease.WithdrawalID != f.payout {
				t.Fatalf("claim = %v, %v; want the answered payout", lease.WithdrawalID, err)
			}
		})
	}
}

// The Tron transaction the payout signed; its window is closed.
func (f *recoveryFixture) signed(t *testing.T, payout uuid.UUID, hash string) {
	t.Helper()
	testutil.WithTriggersDisabled(t, f.db, "signed_transaction_intents", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO signed_transaction_intents (id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation,
			       withdrawal_fencing_token, protocol, protocol_identity, tx_hash, signed_transaction_bytes,
			       signed_transaction_sha256, signer_key_reference, signed_by, signed_at, tron_expiration)
			SELECT gen_random_uuid(), id, blockchain_id, chain_asset_id, 1, 1, 'tron', '{}', ?, '\x01', sha256('\x01'),
			       'key', 'ops-test', now(), now() FROM withdrawals WHERE id = ?`, hash, payout)
	})
}

// An equal payout failed while its bytes may still land: the new one waits, and no door sends it or fails it unseen.
func TestAnEqualFailedPayoutThatMayLandIsNotReleased(t *testing.T) {
	t.Parallel()
	f := newRecoveryFixture(t)
	earlier := f.anotherPayout(t, "2.5", "queued")
	f.signed(t, earlier, paidHash)
	testutil.PastThePayoutEndingRules(t, f.db, func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE withdrawals SET status = 'failed', failure_code = 'failed_by_operator',
			failure_message = 'ended', completed_at = now(), next_attempt_at = NULL WHERE id = ?`, earlier)
	})
	if lease, err := f.claim(t); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the lane claimed %v (%v), want the payout held", lease.WithdrawalID, err)
	}
	if got := f.waitingReason(t, f.payout); got != "needs_operator" {
		t.Fatalf("waiting_reason %q, want needs_operator", got)
	}
	// While the network is unread nothing proves the earlier one dead, and no person can: the merchant reads why.
	testutil.SetCheckpoint(t, f.db, f.network, "live:tron:canonical:v1", `last_error = 'node_request_failed'`)
	if got := f.waitingReason(t, f.payout); got != "network_unavailable" {
		t.Fatalf("waiting_reason %q while the scanner fails, want network_unavailable", got)
	}
	testutil.SetCheckpoint(t, f.db, f.network, "live:tron:canonical:v1", `last_error = NULL`)
	var refusal *DoorRefusal
	if _, err := f.releaseRepeat(t, f.payout); !errors.As(err, &refusal) || refusal.Code != RepeatedPayoutEarlierMayLand ||
		!strings.Contains(refusal.Message, paidHash) {
		t.Fatalf("Send anyway answered %v, want %s naming %s", err, RepeatedPayoutEarlierMayLand, paidHash)
	}
	if got, want := f.consoleHolds(t)(f.payout), heldByRow(uuid.NullUUID{}, uuid.NullUUID{}, paidHash); got != want {
		t.Fatalf("the payout page reads %q, want %q", got, want)
	}
	awaiting := f.awaitingApproval(t, "2.5")
	_, err := f.reject(t, awaiting)
	requireApprovalRefusal(t, err, FailPayoutPaidAfterThePoint)
	if _, err := f.reject(t, awaiting, paidHash); err != nil {
		t.Fatalf("Reject with the person's word on %s: %v", paidHash, err)
	}
	// Only a payout holds its repeat: an equal gas top-up that failed pays no customer.
	tx := f.db.Begin()
	defer tx.Rollback()
	testutil.MustExec(t, tx, `ALTER TABLE withdrawals DISABLE TRIGGER USER`)
	var held bool
	// One to another tag of the same address (XRPL) is another customer's.
	testutil.MustExec(t, tx, `UPDATE withdrawals SET destination_tag = 1 WHERE id = ?`, earlier)
	if err := tx.Raw(`SELECT payout_repeats_outflow(?)`, f.payout).Row().Scan(&held); err != nil || held {
		t.Fatalf("beside a failed payout to another tag the payout is held %t (%v), want free", held, err)
	}
	testutil.MustExec(t, tx, `UPDATE withdrawals SET destination_tag = NULL WHERE id = ?`, earlier)
	testutil.MustExec(t, tx, `UPDATE withdrawals SET kind = 'gas_top_up', external_id = NULL, usd_value = NULL,
		new_destination = NULL WHERE id = ?`, earlier)
	if err := tx.Raw(`SELECT payout_repeats_outflow(?)`, f.payout).Row().Scan(&held); err != nil || held {
		t.Fatalf("beside a failed gas top-up the payout is held %t (%v), want free", held, err)
	}
}

// A failed payout lands after all, and a person ends its repeat on that transfer. One transfer ends one payout: the
// next equal one is sent, and no person is asked.
func TestALandingThatEndedTheRepeatHoldsNoLaterPayout(t *testing.T) {
	t.Parallel()
	f := newRecoveryFixture(t)
	failed := f.anotherPayout(t, "2.5", "queued")
	f.signed(t, failed, paidHash)
	testutil.PastThePayoutEndingRules(t, f.db, func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE withdrawals SET status = 'failed', failure_code = 'protocol_execution_failed',
			failure_message = 'ended', completed_at = now(), next_attempt_at = NULL WHERE id = ?`, failed)
	})
	f.incident(t, f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0), "failed_payout_landed")
	if lease, err := f.claim(t); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("premise: the lane claimed %v (%v), want the repeat held", lease.WithdrawalID, err)
	}
	if _, err := paidByAsRuntime(t, f.db, f.payout, paidHash); err != nil {
		t.Fatalf("premise: This transaction paid it: %v", err)
	}
	next := f.anotherPayout(t, "2.5", "queued")
	if lease, err := f.claim(t); err != nil || lease.WithdrawalID != next {
		t.Fatalf("the lane claims %v (%v), want the next payout; it is held by %s, its merchant reads %q", lease.WithdrawalID,
			err, f.scalar(t, `SELECT COALESCE(string_agg(tx_hash, ','), 'nothing') FROM payout_held_by(?)`, next),
			f.waitingReason(t, next))
	}
}

// A transfer may have paid a payout whose attempts are spent: ended as failed, its merchant would pay it again.
func TestAnExhaustedPayoutATransferPaidWaitsForAPerson(t *testing.T) {
	t.Parallel()
	f := newRecoveryFixture(t)
	f.incident(t, f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0), "outside_outflow")
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE withdrawals SET attempt_count = max_attempts, lease_fencing_token = max_attempts,
			last_attempt_at = now(), next_attempt_at = now() WHERE id = ?`, f.payout)
	})
	reaper, err := withdrawalreaper.NewStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	reaped, err := reaper.FailExhausted(t.Context(), []uuid.UUID{f.network}, 10)
	if got := f.waitingReason(t, f.payout); err != nil || reaped != 0 || got != "needs_operator" {
		t.Fatalf("reaped %d (%v), the merchant reads %q; want the payout left for a person", reaped, err, got)
	}
	// Send anyway sends it: with no attempt left the reaper would end it instead.
	if _, err := f.releaseRepeat(t, f.payout); err != nil {
		t.Fatalf("Send anyway: %v", err)
	}
	if got, want := f.scalar(t, `SELECT concat_ws(' to ', before_state ->> 'max_attempts', after_state ->> 'max_attempts')
		|| ', held by ' || (after_state ->> 'held_by')
		FROM audit_events WHERE target_id = ? AND action = ?`, f.payout.String(), releasePayoutAuditAction), f.scalar(t,
		`SELECT attempt_count || ' to ' || max_attempts || ', held by []' FROM withdrawals WHERE id = ?`, f.payout); got != want {
		t.Fatalf("the audit row says the attempts went from %q, want %s", got, want)
	}
	if reaped, err := reaper.FailExhausted(t.Context(), []uuid.UUID{f.network}, 10); err != nil || reaped != 0 {
		t.Fatalf("after Send anyway reaped %d (%v), want the payout left to its lane", reaped, err)
	}
	var due bool
	if err := f.db.Raw(`SELECT `+outbound.Due("withdrawal")+` FROM withdrawals AS withdrawal WHERE id = ?`,
		f.payout).Row().Scan(&due); err != nil || !due {
		t.Fatalf("after Send anyway the payout is due %t (%v), want its lane to claim it", due, err)
	}
}

// A payout a person ended on a payment by hand lands too, so two transfers stand: the second ends the next equal payout.
// Once a reorg takes the payment by hand, one transfer stands and ends no second payout.
func TestAnEndedPayoutsOwnLandingEndsTheNextOnlyBesideThePaymentThatEndedIt(t *testing.T) {
	t.Parallel()
	for _, stands := range []bool{true, false} {
		t.Run(fmt.Sprintf("the payment by hand stands %t", stands), func(t *testing.T) {
			t.Parallel()
			f := newRecoveryFixture(t)
			first, own := f.anotherPayout(t, "2.5", "queued"), strings.Repeat("0c", 32)
			byHand := f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0)
			if _, err := paidByAsRuntime(t, f.db, first, paidHash); err != nil {
				t.Fatalf("premise: end the first on the payment by hand: %v", err)
			}
			f.signed(t, first, own)
			f.incident(t, f.landed(t, own, recoveryDestination, "2.5", 0, 0), "failed_payout_landed")
			if !stands {
				f.reorgOut(t, byHand)
			}
			if _, err := paidByAsRuntime(t, f.db, f.payout, own); (err == nil) != stands {
				t.Fatalf("This transaction paid it answered %v", err)
			}
			if !stands {
				return
			}
			// The reorg after it leaves one transfer for the two: the first is off chain, though its own bytes stand.
			f.reorgOut(t, byHand)
			var offChain bool
			if err := f.db.Raw(`SELECT `+outbound.OffChain("withdrawal")+` FROM withdrawals AS withdrawal WHERE id = ?`,
				first).Row().Scan(&offChain); err != nil || !offChain {
				t.Fatalf("the first payout counts as off chain: %t (%v), want true", offChain, err)
			}
		})
	}
}
