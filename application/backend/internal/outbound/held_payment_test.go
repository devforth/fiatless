package outbound

import (
	"errors"
	"fmt"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// HOLD_PAYMENTS for one test, which runs alone: the setting is the process's.
func holdPayments(t *testing.T) {
	t.Helper()
	HoldPayments.Store(true)
	t.Cleanup(func() { HoldPayments.Store(false) })
}

// The worker posted and told all it had: its queue is empty.
func (f *kindsFixture) latePassDone(t *testing.T) {
	t.Helper()
	testutil.MustExec(t, f.db, `DELETE FROM late_work_transactions`)
}

func (f *kindsFixture) revert(t *testing.T, transaction uuid.UUID) {
	t.Helper()
	testutil.MustExec(t, f.db, `
		UPDATE chain_events SET status = 'orphaned', finality = 'provisional' WHERE chain_transaction_id = ?`, transaction)
	testutil.MustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = 'reverted', reverted_at = now(), inclusion_block_id = NULL, inclusion_position = NULL,
		       inclusion_block_hash = NULL, current_confirmation_count = 0, confirmed_at = NULL,
		       remaining_confirmation_count = required_confirmation_count, progress_percent = 0
		 WHERE id = ?`, transaction)
	f.latePassDone(t)
}

// A queued sweep is claimed only for the money at its address that no held payment owns. A refused one ends unsigned,
// so the planner plans the address anew.
func TestASweepClaimsNoHeldPaymentsMoney(t *testing.T) {
	type scene struct {
		f       *kindsFixture
		wallet  uuid.UUID
		address string
	}
	pay := func(t *testing.T, s scene, asset uuid.UUID, amount string) uuid.UUID {
		return testutil.SeedCustomerPayment(t, s.f.db, s.wallet, asset, amount)
	}
	held := func(t *testing.T, s scene, asset uuid.UUID, amount string) {
		testutil.HoldPayment(t, s.f.db, pay(t, s, asset, amount), s.wallet, asset)
	}
	release := func(t *testing.T, s scene) {
		testutil.MustExec(t, s.f.db, `UPDATE payment_holds SET status = 'released', answered_at = clock_timestamp()`)
	}
	for name, test := range map[string]struct {
		off bool
		// Queues 5 of the native asset where it queues nothing itself.
		money   func(t *testing.T, s scene)
		claimed bool
	}{
		"the payment it was planned for left with a reorg, the next one is held": {money: func(t *testing.T, s scene) {
			s.f.revert(t, pay(t, s, s.f.native, "5"))
			held(t, s, s.f.native, "5")
		}},
		"the same with the setting turned off since": {off: true, money: func(t *testing.T, s scene) {
			s.f.revert(t, pay(t, s, s.f.native, "5"))
			held(t, s, s.f.native, "5")
		}},
		"the held payment is released": {claimed: true, money: func(t *testing.T, s scene) {
			s.f.revert(t, pay(t, s, s.f.native, "5"))
			held(t, s, s.f.native, "5")
			release(t, s)
		}},
		"its own money is there beside a held payment": {claimed: true, money: func(t *testing.T, s scene) {
			pay(t, s, s.f.native, "5")
			held(t, s, s.f.native, "7")
		}},
		"a part of its money is held": {money: func(t *testing.T, s scene) {
			pay(t, s, s.f.native, "4")
			held(t, s, s.f.native, "7")
		}},
		"a held payment of another coin": {claimed: true, money: func(t *testing.T, s scene) {
			pay(t, s, s.f.native, "5")
			held(t, s, s.f.token, "9")
		}},
		"no payment is confirmed there": {},
		"the payment there is still to be told": {money: func(t *testing.T, s scene) {
			payment := pay(t, s, s.f.native, "5")
			testutil.MustExec(t, s.f.db, `INSERT INTO late_work_transactions (chain_transaction_id, blockchain_id)
				VALUES (?, ?)`, payment, s.f.network)
		}},
		"the payment there is told and its next late pass is due": {claimed: true, money: func(t *testing.T, s scene) {
			payment := pay(t, s, s.f.native, "5")
			testutil.MustExec(t, s.f.db, `
				INSERT INTO ledger_postings (id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
				       source_type, chain_effect_id, created_by, effective_at)
				SELECT gen_random_uuid(), ?, effect.blockchain_id, effect.chain_asset_id, 'credit', effect.amount, 'chain_effect',
				       'chain_effect', effect.id, 'holds-test', now()
				  FROM chain_effects AS effect JOIN chain_events AS event ON event.id = effect.event_id
				 WHERE event.chain_transaction_id = ?`, s.f.nativeAccount, payment)
			testutil.MustExec(t, s.f.db, `INSERT INTO late_work_transactions (chain_transaction_id, blockchain_id)
				VALUES (?, ?)`, payment, s.f.network)
		}},
		"a gap an operator credited is its money": {claimed: true, money: func(t *testing.T, s scene) {
			gap, posting, audit := uuid.New(), uuid.New(), uuid.New()
			testutil.MustExec(t, s.f.db, `
				INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at,
				       created_at)
				VALUES (?, 'system', 'holds-test', 'deposit_gap.credit', 'deposit_gap_incident', ?, '{}'::jsonb, now(), now())`,
				audit, gap.String())
			testutil.MustExec(t, s.f.db, `
				INSERT INTO deposit_gap_incidents (id, blockchain_id, deposit_wallet_id, chain_asset_id, kind, position,
				       chain_balance, ledger_balance, delta)
				VALUES (?, ?, ?, ?, 'deposit_gap', 1, 5, 0, 5)`, gap, s.f.network, s.wallet, s.f.native)
			if err := s.f.db.Transaction(func(tx *gorm.DB) error {
				testutil.MustExec(t, tx, `
					INSERT INTO ledger_postings (id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
					       source_type, at_treasury, audit_event_id, created_by, effective_at)
					VALUES (?, ?, ?, ?, 'credit', 5, 'adjustment', 'operator_adjustment', false, ?, 'holds-test', now())`,
					posting, s.f.nativeAccount, s.f.network, s.f.native, audit)
				return tx.Exec(`
					UPDATE deposit_gap_incidents
					   SET status = 'credited', closed_at = clock_timestamp(), posting_id = ?, audit_event_id = ?,
					       console_audit_event_id = ?, credited_by = 'holds-test', credit_reason = 'test'
					 WHERE id = ?`, posting, audit, audit, gap).Error
			}); err != nil {
				t.Fatalf("credit the gap: %v", err)
			}
		}},
		"an earlier sweep a reorg undid can land again": {money: func(t *testing.T, s scene) {
			pay(t, s, s.f.native, "5")
			earlier := s.f.sweep(t, s.f.native, s.wallet, s.address, "5")
			lease := s.f.claim(t, true)
			sent := s.f.send(t, s.f.store, lease, "0.1")
			landed := s.f.land(t, sent.TxHash, s.address, "0.1", true)
			s.f.postFee(t, landed)
			if err := s.f.settle(); err != nil {
				t.Fatalf("settle the earlier sweep: %v", err)
			}
			if got := s.f.text(t, `SELECT status FROM withdrawals WHERE id = ?`, earlier); got != "confirmed" {
				t.Fatalf("premise: the earlier sweep is %s", got)
			}
			s.f.revert(t, landed)
		}},
		"the setting is off and nothing is held": {off: true, claimed: true},
	} {
		t.Run(name, func(t *testing.T) {
			if !test.off {
				holdPayments(t)
			}
			s := scene{f: newKindsFixture(t)}
			s.wallet, s.address = s.f.depositWallet(t)
			if test.money != nil {
				test.money(t, s)
			}
			sweep := s.f.sweep(t, s.f.native, s.wallet, s.address, "5")
			lease, err := s.f.claimOn(s.f.store, true)
			got := s.f.text(t, `SELECT status || '/' || COALESCE(failure_code, '-') FROM withdrawals WHERE id = ?`, sweep)
			if test.claimed {
				if err != nil || lease.WithdrawalID != sweep || got != "signing/-" {
					t.Fatalf("the sweep is %s (%v), want it claimed", got, err)
				}
				return
			}
			if !errors.Is(err, ErrNoWork) || got != "failed/"+SweepNotAdmittedCode {
				t.Fatalf("the sweep is %s (%v), want it ended as %s", got, err, SweepNotAdmittedCode)
			}
		})
	}
}

// The signing transaction asks again: a payment held since the claim keeps its money.
func TestASweepClaimedBeforeAHoldDoesNotSign(t *testing.T) {
	holdPayments(t)
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	payment := testutil.SeedCustomerPayment(t, f.db, wallet, f.native, "5")
	f.sweep(t, f.native, wallet, address, "5")
	lease := f.claim(t, true)
	testutil.HoldPayment(t, f.db, payment, wallet, f.native)
	if err := f.db.Transaction(func(tx *gorm.DB) error { return admitted(tx, lease) }); !errors.Is(err, ErrNotAdmitted) {
		t.Fatalf("signing beside the hold: %v, want it not admitted", err)
	}
}

// A payout spends the treasury, a gas top-up the treasury's gas: neither is asked whose payment waits.
func TestAPayoutIsNotAskedAboutHeldPayments(t *testing.T) {
	holdPayments(t)
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	testutil.HoldPayment(t, f.db, testutil.SeedCustomerPayment(t, f.db, wallet, f.token, "5"), wallet, f.token)
	topUp, _ := f.topUp(t, wallet, address, "1")
	payout := f.payout(t, f.native, "1")
	for _, want := range []uuid.UUID{topUp, payout} {
		if got := f.claim(t, false).WithdrawalID; got != want {
			t.Fatalf("claimed %s, want %s", got, want)
		}
	}
}

// With the setting off a sweep's claim reads no payment, whatever its address received: the hold's index answers.
func TestWithTheSettingOffAClaimReadsNoPayments(t *testing.T) {
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	for range 3 {
		testutil.SeedCustomerPayment(t, f.db, wallet, f.native, "5")
	}
	f.sweep(t, f.native, wallet, address, "5")
	lease := f.claim(t, true)
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		tables := []string{"chain_effects", "chain_events", "chain_transactions", "payment_holds", "late_work_transactions"}
		before := testutil.RowsRead(t, tx, tables...)
		if err := admitted(tx, lease); err != nil {
			return err
		}
		if read := testutil.RowsRead(t, tx, tables...) - before; read != 0 {
			return fmt.Errorf("the load read %d rows of %v, want none", read, tables)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if kind := f.text(t, `SELECT kind FROM withdrawals WHERE id = ?`, lease.WithdrawalID); kind !=
		string(models.WithdrawalKindSweep) {
		t.Fatalf("premise: claimed a %s", kind)
	}
}
