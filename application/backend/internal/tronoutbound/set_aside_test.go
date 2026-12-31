package tronoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// The code a payout the claim cannot load is counted under.
const notAdmittedCode = "withdrawal_not_admitted_for_signing"

func (f adoptionFixture) payoutStates(t *testing.T, ids []uuid.UUID) string {
	t.Helper()
	return f.text(t, `
		SELECT string_agg(DISTINCT status || '/' || attempt_count, ',') FROM withdrawals WHERE id IN ?`, ids)
}

// Spliced into a SQL literal, so no quote.
const injectedClaimRefusal = "the database refuses the claim of this payout"

// Every claim took the same payout and failed, so nothing behind it on the network was paid: withdrawals of its token
// were turned off after it queued, or the database refused the claim's own write. Now it waits for an operator.
func TestAPayoutItsLaneCannotClaimIsSetAsideAndTheOthersArePaid(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// Breaks the poison's claims; returns how a claim then fails, the code it counts under, and the repair.
		poison func(t *testing.T, f adoptionFixture) (id uuid.UUID, failed func(error) bool, code string, repair func())
	}{
		{"its lane cannot load it", func(t *testing.T, f adoptionFixture) (uuid.UUID, func(error) bool, string, func()) {
			poison := f.seedTRC20Payout(t)
			mustExec(t, f.db, `UPDATE chain_assets SET withdraw_enabled = false WHERE id = ?`,
				poison.assetID)
			return poison.withdrawalID, func(err error) bool { return errors.Is(err, ErrNotAdmitted) }, notAdmittedCode,
				func() {
					mustExec(t, f.db, `UPDATE chain_assets SET withdraw_enabled = true WHERE id = ?`,
						poison.assetID)
				}
		}},
		{"the database refuses its claim", func(t *testing.T, f adoptionFixture) (uuid.UUID, func(error) bool, string, func()) {
			poison := f.seedPayout(t, f.assetID, "1")
			mustExec(t, f.db, `CREATE FUNCTION test_refuse_claim() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN RAISE EXCEPTION '`+injectedClaimRefusal+`' USING ERRCODE = '23514'; END $$`)
			mustExec(t, f.db, `CREATE TRIGGER test_refuse_claim BEFORE UPDATE ON withdrawals FOR EACH ROW
				WHEN (NEW.id = '`+poison.String()+`'::uuid AND NEW.status = 'signing') EXECUTE FUNCTION test_refuse_claim()`)
			return poison, func(err error) bool { return err != nil && strings.Contains(err.Error(), injectedClaimRefusal) },
				"payout_claim_refused SQLSTATE 23514",
				func() { mustExec(t, f.db, `DROP TRIGGER test_refuse_claim ON withdrawals`) }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdoptionFixture(t)
			f.park(t, f.withdrawalID)
			poison, failed, code, repair := tc.poison(t, f)
			var others []uuid.UUID
			for range 9 {
				others = append(others, f.seedPayout(t, f.assetID, "1"))
			}
			node := &treasuryNode{trx: plentySun, tokens: plentySun}
			f.asRuntime(t, node, func(_ *Store, worker *Worker) {
				for claim := 1; claim <= quarantine.Threshold; claim++ {
					if err := worker.ProcessNext(context.Background()); !failed(err) {
						t.Fatalf("claim %d = %v, want the poison's failure", claim, err)
					}
				}
				f.cycle(t, worker, len(others))
			})
			if got := f.payoutStates(t, others); got != "broadcast/1" || node.sent != 9 {
				t.Fatalf("the other nine are %s after %d sends, want all broadcast/1", got, node.sent)
			}
			want := fmt.Sprintf("operator_attention/%d/%s", quarantine.Threshold, code)
			if got := testutil.SetAsideState(t, f.db, quarantine.Payout, poison); got != want {
				t.Fatalf("the poison is %s, want %s", got, want)
			}

			// A new process: only the database remembers the case.
			f.asRuntime(t, node, func(_ *Store, worker *Worker) { f.cycle(t, worker, 1) })
			if got := f.payoutStates(t, []uuid.UUID{poison}); got != "queued/0" || node.sent != 9 {
				t.Fatalf("after a restart the poison is %s after %d sends, want it still set aside, unclaimed", got, node.sent)
			}

			testutil.ReturnSetAside(t, f.db, poison)
			f.asRuntime(t, node, func(_ *Store, worker *Worker) {
				if err := worker.ProcessNext(context.Background()); !failed(err) {
					t.Fatalf("the returned payout's claim = %v, want it claimed and refused again", err)
				}
				if got := testutil.SetAsideState(t, f.db, quarantine.Payout, poison); got != "counting/1/"+code {
					t.Fatalf("after the door the poison is %s, want a new run", got)
				}
				repair()
				f.cycle(t, worker, 1)
			})
			if got := f.payoutStates(t, []uuid.UUID{poison}); got != "broadcast/1" || node.sent != 10 {
				t.Fatalf("the repaired payout is %s after %d sends, want broadcast/1", got, node.sent)
			}
			if got := testutil.SetAsideState(t, f.db, quarantine.Payout, poison); got != "none" {
				t.Fatalf("the paid payout still carries %s", got)
			}
		})
	}
}

// A serialization failure is the database's, never the payout's: neither a claim nor a settlement it rolls back
// counts toward setting the payout aside.
func TestATransientFailureNeverCountsTowardSettingAPayoutAside(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	payout := f.withdrawalID
	node := &treasuryNode{trx: plentySun, tokens: plentySun}
	serialization := func(err error) bool {
		var refusal *pgconn.PgError
		return errors.As(err, &refusal) && refusal.Code == "40001"
	}
	lift := testutil.FailSetAsideClears(t, f.db)
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for claim := 0; claim <= quarantine.Threshold; claim++ {
			if err := worker.ProcessNext(context.Background()); !serialization(err) {
				t.Fatalf("claim %d = %v, want the serialization failure", claim, err)
			}
		}
		lift()
		f.cycle(t, worker, 1)
	})
	if got := f.payoutStates(t, []uuid.UUID{payout}); got != "broadcast/1" {
		t.Fatalf("the payout is %s once the database answers, want broadcast/1", got)
	}

	f.landAt(t, f.text(t, `SELECT tx_hash FROM signed_transaction_intents WHERE withdrawal_id = ?`, payout),
		268_000, 42, "50")
	mustExec(t, f.db, `
		CREATE FUNCTION test_transient_settlement() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.withdrawal_id = '`+payout.String()+`'::uuid THEN
				RAISE EXCEPTION 'could not serialize access' USING ERRCODE = '40001';
			END IF;
			RETURN NULL;
		END $$`)
	mustExec(t, f.db, `CREATE CONSTRAINT TRIGGER test_transient_settlement AFTER INSERT ON ledger_postings
		NOT DEFERRABLE FOR EACH ROW EXECUTE FUNCTION test_transient_settlement()`)
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for pass := 0; pass <= quarantine.Threshold; pass++ {
			if err := worker.SettleNext(context.Background()); !errors.Is(err, outbound.ErrSettlementRefused) ||
				!serialization(err) {
				t.Fatalf("pass %d = %v, want the serialization failure", pass, err)
			}
		}
		mustExec(t, f.db, `DROP TRIGGER test_transient_settlement ON ledger_postings`)
		if err := worker.SettleNext(context.Background()); err != nil {
			t.Fatalf("settle once the database answers: %v", err)
		}
	})
	if got := f.payoutStates(t, []uuid.UUID{payout}); got != "confirmed/1" {
		t.Fatalf("the payout is %s, want confirmed", got)
	}
	if got := testutil.SetAsideState(t, f.db, quarantine.Payout, payout); got != "none" {
		t.Fatalf("serialization failures left %s", got)
	}
}

// Before, a refused settlement only went to the back of the line and was refused again every pass, for good.
func TestASettlementTheLedgerKeepsRefusingIsSetAsideAndTheOthersSettle(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	payouts := []uuid.UUID{f.withdrawalID}
	for range 9 {
		payouts = append(payouts, f.seedPayout(t, f.assetID, "1"))
	}
	node := &treasuryNode{trx: plentySun, tokens: plentySun}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) { f.cycle(t, worker, len(payouts)) })
	for index, id := range payouts {
		f.landAt(t, f.text(t, `SELECT tx_hash FROM signed_transaction_intents WHERE withdrawal_id = ?`, id),
			268_000, int64(42+index), fmt.Sprintf("%02x", 0x50+index))
	}
	poison := payouts[3]
	refuseSettlementPostings(t, f.db, poison, false)
	settle := func(worker *Worker) error { return worker.SettleNext(context.Background()) }

	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		refused := 0
		for pass := 0; pass < len(payouts)-1+quarantine.Threshold; pass++ {
			err := settle(worker)
			if errors.Is(err, outbound.ErrSettlementRefused) && strings.Contains(err.Error(), injectedRefusal) {
				refused++
			} else if err != nil {
				t.Fatalf("pass %d: %v", pass, err)
			}
		}
		if refused != quarantine.Threshold {
			t.Fatalf("the poison was refused %d times, want %d", refused, quarantine.Threshold)
		}
		if err := settle(worker); err != nil {
			t.Fatalf("the pass after the poison was set aside = %v, want nothing to settle", err)
		}
	})
	if got := f.payoutStates(t, append(append([]uuid.UUID{}, payouts[:3]...), payouts[4:]...)); got != "confirmed/1" {
		t.Fatalf("the other nine are %s, want all confirmed", got)
	}
	want := fmt.Sprintf("operator_attention/%d/%s SQLSTATE 23514", quarantine.Threshold, outbound.SettlementRefusedCode)
	if got := testutil.SetAsideState(t, f.db, quarantine.Payout, poison); got != want {
		t.Fatalf("the poison is %s, want %s", got, want)
	}

	// A new process passes it by; the door returns it, and it is refused again while nothing is fixed.
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := settle(worker); err != nil {
			t.Fatalf("after a restart the lane = %v, want the poison still set aside", err)
		}
		testutil.ReturnSetAside(t, f.db, poison)
		if err := settle(worker); !errors.Is(err, outbound.ErrSettlementRefused) {
			t.Fatalf("the returned payout's settlement = %v, want it refused again", err)
		}
		if got := testutil.SetAsideState(t, f.db, quarantine.Payout, poison); got !=
			"counting/1/"+outbound.SettlementRefusedCode+" SQLSTATE 23514" {
			t.Fatalf("after the door the poison is %s, want a new run", got)
		}
		mustExec(t, f.db, `DROP TRIGGER test_refuse_settlement ON ledger_postings`)
		if err := settle(worker); err != nil {
			t.Fatalf("settle the repaired payout: %v", err)
		}
	})
	if got := f.payoutStates(t, []uuid.UUID{poison}); got != "confirmed/1" {
		t.Fatalf("the repaired payout is %s, want confirmed", got)
	}
	if got := testutil.SetAsideState(t, f.db, quarantine.Payout, poison); got != "none" {
		t.Fatalf("the settled payout still carries %s", got)
	}
}

// A reorg takes the failed transaction of one payout under each settlement of it, so the schema refuses to end it: the
// others settle in the same passes, and it is set aside for an operator until the chain holds its failure.
func TestAPayoutTheSchemaRefusesToFailIsSetAsideAndTheOthersSettle(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	others := []uuid.UUID{f.seedPayout(t, f.assetID, "1"), f.seedPayout(t, f.assetID, "2"), f.seedPayout(t, f.assetID, "3")}
	node := &treasuryNode{trx: plentySun, tokens: plentySun}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) { f.cycle(t, worker, 1+len(others)) })
	hash := func(payout uuid.UUID) string {
		return f.text(t, `SELECT tx_hash FROM signed_transaction_intents WHERE withdrawal_id = ?`, payout)
	}
	f.observeOutcome(t, hash(f.withdrawalID), 268_000, false)
	for index, id := range others {
		f.landAt(t, hash(id), 268_000, int64(43+index), fmt.Sprintf("%02x", 0x60+index))
	}
	stop := testutil.ReorgAsThePayoutFails(t, f.db, f.withdrawalID)
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for pass := range len(others) + quarantine.Threshold {
			if err := worker.SettleNext(context.Background()); err != nil {
				testutil.RequireRefusal(t, err, "23514", "payout_failed_on_chain", fmt.Sprintf("pass %d", pass))
			}
			if got := f.payoutStates(t, others); pass == len(others) && got != "confirmed/1" {
				t.Fatalf("after %d passes the others are %s, want all confirmed", pass+1, got)
			}
		}
		if err := worker.SettleNext(context.Background()); err != nil {
			t.Fatalf("the pass after it was set aside = %v, want nothing to settle", err)
		}
		if got := f.settlementState(t, f.withdrawalID) + " " + testutil.SetAsideState(t, f.db, quarantine.Payout,
			f.withdrawalID); got != "broadcast/settlement_refused/holds=2/postings=0 operator_attention/5/"+
			"settlement_refused SQLSTATE 23514 payout_failed_on_chain" {
			t.Fatalf("the refused payout is %s", got)
		}
		stop()
		testutil.ReturnSetAside(t, f.db, f.withdrawalID)
		if err := worker.SettleNext(context.Background()); err != nil {
			t.Fatalf("settle it once the chain holds its failure: %v", err)
		}
	})
	if got := f.payoutStates(t, []uuid.UUID{f.withdrawalID}); got != "failed/1" {
		t.Fatalf("the payout is %s, want failed on its own transaction", got)
	}
}
