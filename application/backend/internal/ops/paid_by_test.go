package ops

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const paidByReason = "sent by hand from the treasury"

// The console's button "This transaction paid it", and its row.
func paidByRequest(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, txHash string) PaidByRequest {
	t.Helper()
	return PaidByRequest{WithdrawalID: withdrawalID, TxHash: txHash, ConsoleDoor: consoleDoor(t, db, paidByConsoleAction,
		"withdrawal", withdrawalID.String(), map[string]any{"transaction": txHash, "reason": paidByReason})}
}

func paidByAsRuntime(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, txHash string) (PaidPayout, error) {
	t.Helper()
	request := paidByRequest(t, db, withdrawalID, txHash)
	return asRuntime(t, db, func(runtime *gorm.DB) (PaidPayout, error) {
		return PayoutPaidBy(context.Background(), runtime, request)
	})
}

// Another payout to the fixture's destination, in the first status its request can give it.
func (f *recoveryFixture) anotherPayout(t *testing.T, amount, status string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy, status,
			next_attempt_at, approval_reason, usd_value, requested_by, external_id
		) SELECT ?, blockchain_id, chain_asset_id, ?::numeric, 'address', destination_address, 'normal', ?,
		         CASE WHEN ? = 'queued' THEN clock_timestamp() END, CASE WHEN ? = 'needs_approval' THEN 'over the limit' END,
		         12000, 'recovery-test', gen_random_uuid()::text FROM withdrawals WHERE id = ?`,
		id, amount, status, status, status, f.payout)
	return id
}

func (f *recoveryFixture) awaitingApproval(t *testing.T, amount string) uuid.UUID {
	t.Helper()
	return f.anotherPayout(t, amount, "needs_approval")
}

func (f *recoveryFixture) reject(t *testing.T, payout uuid.UUID, notPaidBy ...string) (PayoutDecision, error) {
	t.Helper()
	return decideAsRuntime(t, f.db, PayoutDecisionRequest{WithdrawalID: payout, Reason: approvalDecisionReason,
		NotPaidBy: notPaidBy, Operator: "operator:console", ConsoleAuditEventID: approvalConsoleRow(t, f.db,
			rejectPayoutConsoleAction, payout.String(), map[string]any{"reason": approvalDecisionReason,
				"not_paid_by": append([]string{}, notPaidBy...)}, 0)})
}

// A Count of the network's native coin through this position.
func (f *recoveryFixture) countThrough(t *testing.T, position int64) {
	t.Helper()
	audit, posting := uuid.New(), uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		VALUES (?, 'system', 'recovery-test', 'treasury.counted', 'chain_asset', ?, now())`, audit, f.native.String())
	testutil.MustExec(t, f.db, `
		INSERT INTO ledger_postings (id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
		                             source_type, audit_event_id, created_by, effective_at)
		SELECT ?, id, blockchain_id, chain_asset_id, 'credit', 1, 'adjustment', 'operator_adjustment', ?, 'recovery-test', now()
		  FROM ledger_accounts WHERE chain_asset_id = ?`, posting, audit, f.native)
	testutil.MustExec(t, f.db, `
		INSERT INTO treasury_counts (blockchain_id, chain_asset_id, position, custody_balance, counted, gap, posting_id,
		                             audit_event_id, console_audit_event_id, reason, created_by)
		VALUES (?, ?, ?, 2, 1, 1, ?, ?, ?, 'counted by hand', 'recovery-test')`, f.network, f.native, position, posting, audit, audit)
}

// What the ledger holds of the network's native coin.
func (f *recoveryFixture) ledger(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `SELECT trim_scale(sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END))::text
		FROM ledger_postings WHERE chain_asset_id = ?`, f.native)
}

// status/hash, active holds, payout.confirmed events, the button's audit rows and the payout's set-aside item.
func (f *recoveryFixture) paidState(t *testing.T, payout uuid.UUID) string {
	t.Helper()
	return f.scalar(t, `
		SELECT w.status || '/' || COALESCE(w.tx_hash, '-') ||
		       ' holds=' || (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id AND status = 'active') ||
		       ' events=' || (SELECT count(*) FROM outbox_events
		                       WHERE aggregate_id = w.id::text AND event_type = 'payout.confirmed') ||
		       ' audits=' || (SELECT count(*) FROM audit_events
		                       WHERE action = '`+paidByAuditAction+`' AND target_id = w.id::text
		                         AND actor_id = 'owner@example.test') ||
		       ' set_aside=' || (SELECT count(*) FROM lane_item_quarantine WHERE item_id = w.id)
		  FROM withdrawals AS w WHERE w.id = ?`, payout)
}

// A payout that never signed ends on the transfer someone sent by hand, wherever it waits: the ledger falls by what the
// transfer took, once, and an equal new payout is sent with no person.
func TestATransferSentByHandEndsAPayoutThatNeverSigned(t *testing.T) {
	for _, family := range []recoveryFamily{tronRecovery, evmRecovery} {
		for name, wait := range map[string]func(t *testing.T, f *recoveryFixture) uuid.UUID{
			"queued": func(_ *testing.T, f *recoveryFixture) uuid.UUID { return f.payout },
			"needs approval": func(t *testing.T, f *recoveryFixture) uuid.UUID {
				testutil.MustExec(t, f.db, `UPDATE withdrawals SET status = 'failed', failure_code = 'failed_by_operator',
					failure_message = 'not this one', next_attempt_at = NULL, completed_at = clock_timestamp(),
					updated_at = clock_timestamp() WHERE id = ?`, f.payout)
				return f.awaitingApproval(t, "2.5")
			},
			"set aside": func(t *testing.T, f *recoveryFixture) uuid.UUID {
				failPayoutClaims(t, f.db, f.network, f.payout, quarantine.Threshold)
				return f.payout
			},
			"queued again after its worker died": func(t *testing.T, f *recoveryFixture) uuid.UUID {
				requeueAfterADeadClaim(t, f.db, f.network, f.payout)
				return f.payout
			},
		} {
			if family.namespace != "tron" && name == "queued again after its worker died" {
				continue // the fixture's lane is Tron's
			}
			t.Run(family.namespace+"/"+name, func(t *testing.T) {
				f := newRecoveryFixtureOn(t, family)
				payout, before := wait(t, f), f.ledger(t)
				f.incident(t, f.landed(t, paidHash, f.family.destination, "2.5", 1000, 0), "outside_outflow")
				paid, err := paidByAsRuntime(t, f.db, payout, " "+paidHash+" ")
				if err == nil {
					t.Fatal("the button took a hash the console did not record")
				}
				if paid, err = paidByAsRuntime(t, f.db, payout, paidHash); err != nil {
					t.Fatalf("the button: %v", err)
				}
				if paid.Status != "confirmed" || paid.TxHash != paidHash || paid.PostedEffects != 2 ||
					paid.ReleasedHolds != 0 || paid.NetworkID != f.network || paid.By != "owner@example.test" {
					t.Fatalf("the button answered %+v", paid)
				}
				if got, want := f.paidState(t, payout), "confirmed/"+paidHash+" holds=0 events=1 audits=1 set_aside=0"; got != want {
					t.Fatalf("the payout is %s, want %s", got, want)
				}
				if got := f.scalar(t, `SELECT (?::numeric - ?::numeric = 2.5 + 1000 / power(10::numeric, ?))::text`, before,
					f.ledger(t), f.family.decimals); got != "true" {
					t.Fatalf("the ledger went from %s to %s, want 2.5 and the fee less", before, f.ledger(t))
				}
				_, err = paidByAsRuntime(t, f.db, payout, paidHash)
				requireDoorRefusal(t, err, PayoutEnded)
				_, err = failPayoutAsRuntime(t, f.db, failRequest(t, f.db, payout, paidHash))
				requireDoorRefusal(t, err, FailPayoutStands)

				second := f.anotherPayout(t, "2.5", "queued")
				if got := f.scalar(t, `SELECT public.payout_repeats_outflow(?)::text`, second); got != "false" {
					t.Fatal("the transfer that ended one payout holds a new equal one")
				}
				_, err = paidByAsRuntime(t, f.db, second, paidHash)
				requireDoorRefusal(t, err, PaidByNotThis)
				if f.family.namespace == "tron" {
					if lease, err := f.claim(t); err != nil || lease.WithdrawalID != second {
						t.Fatalf("the lane claims %v (%v), want the new payout with no person", lease.WithdrawalID, err)
					}
				}
			})
		}
	}
}

// The transfer that ended a payout nothing signed goes with its block and lands again, twice, the second time with
// another fee and log index: each landing takes what the transfer moved, its own fee and all, from the ledger again.
func TestATransferSentByHandIsCountedAgainEachTimeItLandsAgain(t *testing.T) {
	for _, family := range []recoveryFamily{tronRecovery, evmRecovery} {
		t.Run(family.namespace, func(t *testing.T) {
			f := newRecoveryFixtureOn(t, family)
			transfer := f.landed(t, paidHash, f.family.destination, "2.5", 1000, 0)
			before := f.ledger(t)
			less := func(feeAtomic int64) string {
				return f.scalar(t, `SELECT trim_scale(?::numeric - 2.5 - ? / power(10::numeric, ?))::text`, before, feeAtomic,
					f.family.decimals)
			}
			if _, err := paidByAsRuntime(t, f.db, f.payout, paidHash); err != nil {
				t.Fatalf("the button: %v", err)
			}
			if got := f.ledger(t); got != less(1000) {
				t.Fatalf("premise: the button left the ledger at %s, want %s", got, less(1000))
			}
			for landing, fee := range []int64{1000, 1250} {
				f.reorgOut(t, transfer)
				if got := f.ledger(t); got != before {
					t.Fatalf("reorg %d left the ledger at %s, want %s", landing+1, got, before)
				}
				if fee != 1000 {
					f.rewritten(t, transfer, fee)
				}
				f.landAgain(t, transfer)
				if got := f.ledger(t); got != less(fee) {
					t.Fatalf("landing %d left the ledger at %s, want %s", landing+2, got, less(fee))
				}
			}
		})
	}
}

// The scanner's record of the transaction with another fee, behind other transactions of its block: it retires the
// orphaned events and writes new ones.
func (f *recoveryFixture) rewritten(t *testing.T, transaction uuid.UUID, feeAtomic int64) {
	t.Helper()
	testutil.MustExec(t, f.db, `
		UPDATE chain_transactions SET fee = ?::numeric / power(10::numeric, ?), raw_fee = ?, updated_at = clock_timestamp() WHERE id = ?`,
		feeAtomic, f.family.decimals, strconv.FormatInt(feeAtomic, 10), transaction)
	testutil.MustExec(t, f.db, `UPDATE chain_events SET event_key = event_key || '#superseded:' || id::text
		WHERE chain_transaction_id = ?`, transaction)
	testutil.MustExec(t, f.db, `
		WITH written AS (
			INSERT INTO chain_events (
				id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind,
				source, status, finality, allowlist_revision, event_time, created_at, updated_at)
			SELECT md5(id::text)::uuid, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			       replace(split_part(event_key, '#', 1), ':root', ':log:7'), tx_id, event_kind, source, 'canonical', 'provisional', allowlist_revision,
			       event_time, now(), now()
			  FROM chain_events WHERE chain_transaction_id = ?
			RETURNING id)
		INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount,
		                           raw_amount, kind)
		SELECT gen_random_uuid(), old.blockchain_id, written.id, old.effect_key, old.effect_index, old.chain_asset_id,
		       old.address, CASE old.kind WHEN 'fee' THEN -(?::numeric / power(10::numeric, ?)) ELSE old.amount END,
		       CASE old.kind WHEN 'fee' THEN '-' || ? ELSE old.raw_amount END, old.kind
		  FROM chain_effects AS old JOIN written ON written.id = md5(old.event_id::text)::uuid`,
		transaction, feeAtomic, f.family.decimals, strconv.FormatInt(feeAtomic, 10))
}

// The scanner's rewind of the transaction's block.
func (f *recoveryFixture) reorgOut(t *testing.T, transaction uuid.UUID) {
	t.Helper()
	worker, err := confirmationworker.NewProcessor(f.db, "recovery-reorg")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		now, err := dbclock.Wall(tx)
		if err != nil {
			return err
		}
		if err := tx.Exec(`
			UPDATE chain_transactions
			   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL, inclusion_block_hash = NULL,
			       current_confirmation_count = 0, remaining_confirmation_count = required_confirmation_count,
			       progress_percent = 0, required_position = NULL, processed_position = NULL, scanner_stale = true,
			       scanner_lag = NULL, confirmation_calculated_at = ?, reverted_at = ?, updated_at = ?
			 WHERE id = ?`, now, now, now, transaction).Error; err != nil {
			return err
		}
		if err := worker.ReverseReorgTx(context.Background(), tx, transaction, now); err != nil {
			return err
		}
		return tx.Exec(`UPDATE chain_events SET status = 'orphaned', finality = 'provisional', updated_at = ?
			WHERE chain_transaction_id = ?`, now, transaction).Error
	}); err != nil {
		t.Fatalf("rewind the block: %v", err)
	}
}

// The transaction in a new block, confirmed by the worker.
func (f *recoveryFixture) landAgain(t *testing.T, transaction uuid.UUID) {
	t.Helper()
	f.position++
	block, blockHash := uuid.New(), fmt.Sprintf("recovery-block-%d-again", f.position)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, ?, ?, 'recovery-parent', now(), 'canonical')`, block, f.network, f.position, blockHash)
	testutil.MustExec(t, f.db, `
		UPDATE chain_transactions
		   SET inclusion_block_id = ?, inclusion_position = ?, inclusion_block_hash = ?, state = 'detected',
		       scanner_stale = false, confirmed_at = NULL, reverted_at = NULL,
		       required_position = ? + required_confirmation_count - 1, updated_at = clock_timestamp()
		 WHERE id = ?`, block, f.position, blockHash, f.position, transaction)
	testutil.MustExec(t, f.db, `
		UPDATE chain_events SET block_id = ?, block_position = ?, block_hash = ?, status = 'canonical',
		       updated_at = clock_timestamp()
		 WHERE chain_transaction_id = ? AND event_key NOT LIKE '%#superseded:%'`, block, f.position, blockHash, transaction)
	testutil.MustExec(t, f.db, `UPDATE chain_sync_checkpoints SET next_position = 100, observed_position = 99
		WHERE blockchain_id = ?`, f.network)
	f.confirmations(t)
	if got := f.scalar(t, `SELECT state FROM chain_transactions WHERE id = ?`, transaction); got != "confirmed" {
		t.Fatalf("premise: the transaction is %s, want confirmed", got)
	}
}

// The confirmation worker until it finds no more work, late work too.
func (f *recoveryFixture) confirmations(t *testing.T) {
	t.Helper()
	worker, err := confirmationworker.NewProcessor(f.db, "recovery-confirmations")
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		if err = worker.ProcessNext(context.Background(), f.network, "live:"+f.family.prefix+":canonical:v1"); err != nil {
			break
		}
	}
	if !errors.Is(err, confirmationworker.ErrNoTransaction) {
		t.Fatalf("drain the confirmation worker: %v", err)
	}
}

// What the button refuses, and that a refusal changes nothing.
func TestTheButtonRefusesATransactionThatDidNotPayThePayout(t *testing.T) {
	f := newRecoveryFixture(t)
	pending := f.landed(t, earlierHash, recoveryDestination, "2.5", 0, 0)
	testutil.WithTriggersDisabled(t, f.db, "chain_transactions", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE chain_transactions SET state = 'detected', confirmed_at = NULL,
			current_confirmation_count = 0, remaining_confirmation_count = required_confirmation_count,
			progress_percent = 0 WHERE id = ?`, pending)
	})
	f.landed(t, paidHash, recoveryDestination, "2.4", 0, 0)
	f.landed(t, otherHash, "TLsV52sRDL79HXGGm9yzwKibb6BeruhUzy", "2.5", 0, 0)
	f.landedFrom(t, "TLsV52sRDL79HXGGm9yzwKibb6BeruhUzy", lateHash, recoveryDestination, "2.5", 0, 0)
	for name, tc := range map[string]struct{ hash, code string }{
		"unknown":               {betweenHash, PaidByNotConfirmed},
		"not confirmed":         {earlierHash, PaidByNotConfirmed},
		"another amount":        {paidHash, PaidByNotThis},
		"another destination":   {otherHash, PaidByNotThis},
		"not from the treasury": {lateHash, PaidByNotThis},
	} {
		_, err := paidByAsRuntime(t, f.db, f.payout, tc.hash)
		var refusal *DoorRefusal
		if !errors.As(err, &refusal) || refusal.Code != tc.code {
			t.Errorf("%s: %v, want %s", name, err, tc.code)
		}
	}
	if got := f.paidState(t, f.payout); got != "queued/- holds=0 events=0 audits=0 set_aside=0" {
		t.Errorf("the refused button left the payout %s", got)
	}
}

// Two persons confirm two equal payouts on one transfer at once, by the button or by the recovery's match: the second
// waits for the first, and is refused.
func TestTwoPersonsConfirmTwoPayoutsOnOneTransferOnce(t *testing.T) {
	type door func(t *testing.T, f *recoveryFixture, payout uuid.UUID) func(db *gorm.DB) error
	var button, match door = func(t *testing.T, f *recoveryFixture, payout uuid.UUID) func(db *gorm.DB) error {
		request := paidByRequest(t, f.db, payout, paidHash)
		return func(db *gorm.DB) error {
			_, err := PayoutPaidBy(context.Background(), db, request)
			return err
		}
	}, func(_ *testing.T, _ *recoveryFixture, payout uuid.UUID) func(db *gorm.DB) error {
		return func(db *gorm.DB) error {
			_, err := MatchRecoveredPayout(context.Background(), db, MatchRecoveredPayoutRequest{WithdrawalID: payout,
				TxHash: paidHash, Operator: "bob", Reason: "the old database sent it"})
			return err
		}
	}
	for name, doors := range map[string]struct {
		first, second door
		refused       func(t *testing.T, err error)
	}{
		"the button twice": {button, button, func(t *testing.T, err error) { requireDoorRefusal(t, err, PaidByNotThis) }},
		"the match first":  {match, button, func(t *testing.T, err error) { requireDoorRefusal(t, err, PaidByNotThis) }},
		"the button first": {button, match, func(t *testing.T, err error) {
			requireRecoveryRefusal(t, err, RecoveryTransferNotUnknown)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			if _, err := BeginRecovery(context.Background(), f.db, BeginRecoveryRequest{
				RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
				t.Fatal(err)
			}
			other := f.anotherPayout(t, "2.5", "queued")
			f.landed(t, paidHash, recoveryDestination, "2.5", 1100000, 0)
			one, two := doors.first(t, f, f.payout), doors.second(t, f, other)

			first := f.db.Begin()
			t.Cleanup(func() { first.Rollback() })
			if err := one(first); err != nil {
				t.Fatalf("the first person: %v", err)
			}
			done := make(chan error, 1)
			go func() { done <- two(f.db) }()
			for deadline := time.Now().Add(20 * time.Second); f.scalar(t, `SELECT count(*)::text FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock'`) != "1"; time.Sleep(5 * time.Millisecond) {
				if len(done) > 0 || time.Now().After(deadline) {
					t.Fatalf("the second person never waited for the first: %v", <-done)
				}
			}
			if err := first.Commit().Error; err != nil {
				t.Fatal(err)
			}
			doors.refused(t, <-done)
			if got := f.scalar(t, `SELECT string_agg(status, ',' ORDER BY status) FROM withdrawals WHERE id IN (?, ?)`,
				f.payout, other) + " " + f.ledger(t); got != "confirmed,queued 96.4" {
				t.Fatalf("the two payouts and the ledger are %s, want one confirmed and 96.4", got)
			}
		})
	}
}

// What the transfer took is in the ledger once: a Count that covers it, or the scanner's own posting, leaves the
// button nothing to post, and the confirmation worker nothing after it.
func TestTheButtonPostsNothingTheLedgerAlreadyCounts(t *testing.T) {
	for name, counted := range map[string]func(t *testing.T, f *recoveryFixture, paying uuid.UUID){
		"a Count covers it": func(t *testing.T, f *recoveryFixture, _ uuid.UUID) { f.countThrough(t, f.position) },
		"the scanner posted it": func(t *testing.T, f *recoveryFixture, paying uuid.UUID) {
			if posted, err := postTreasuryMovement(f.db, paying, "the treasury branch"); err != nil || posted != 2 {
				t.Fatalf("premise: %d effects posted, %v", posted, err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			paying := f.landed(t, paidHash, recoveryDestination, "2.5", 1100000, 0)
			counted(t, f, paying)
			before := f.ledger(t)
			paid, err := paidByAsRuntime(t, f.db, f.payout, paidHash)
			if err != nil || paid.PostedEffects != 0 || paid.Status != "confirmed" {
				t.Fatalf("the button = %+v, %v; want the payout confirmed and nothing posted", paid, err)
			}
			testutil.WithTriggersDisabled(t, f.db, "chain_transactions", func(tx *gorm.DB) {
				testutil.MustExec(t, tx, `UPDATE chain_transactions SET canonicality_generation = 1 WHERE id = ?`, paying)
			})
			f.confirmations(t)
			if got := f.ledger(t); got != before {
				t.Fatalf("the ledger went from %s to %s", before, got)
			}
		})
	}
}

// Neither button acts on a payout its lane works on, and "It was not paid" sends one that waits for approval to Reject.
func TestNeitherButtonActsOnAPayoutInFlight(t *testing.T) {
	f := newRecoveryFixture(t)
	f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0)
	waiting := f.awaitingApproval(t, "7")
	_, err := failPayoutAsRuntime(t, f.db, failRequest(t, f.db, waiting))
	requireDoorRefusal(t, err, FailPayoutAwaitsApproval)
	if lease, err := f.claim(t); err != nil || lease.WithdrawalID != f.payout {
		t.Fatalf("premise: the claim is %v, %v", lease.WithdrawalID, err)
	}
	_, err = paidByAsRuntime(t, f.db, f.payout, paidHash)
	requireDoorRefusal(t, err, PayoutInFlight)
	_, err = failPayoutAsRuntime(t, f.db, failRequest(t, f.db, f.payout, paidHash))
	requireDoorRefusal(t, err, PayoutInFlight)
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, f.payout); got != "signing" {
		t.Fatalf("the refused buttons left the payout %s", got)
	}
}

// A transfer recorded during a recovery is known like any other: after the accept, Reject names it to the person who
// ends the payout it paid.
func TestRejectRefusesAPayoutATransferRecordedInARecoveryPaid(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	payout := f.awaitingApproval(t, "3")
	if _, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{RecoveryPoint: time.Now().Add(-time.Minute),
		Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	f.landed(t, paidHash, recoveryDestination, "3", 1100000, 0)
	if _, err := RecordRecoveredOutflow(ctx, f.db, RecordRecoveredOutflowRequest{BlockchainID: f.network, TxHash: paidHash,
		Operator: "bob", Reason: "the old database sent it"}); err != nil {
		t.Fatalf("record: %v", err)
	}
	f.scanned(t)
	if _, err := SetRecoveryIndexFloor(ctx, f.db, SetRecoveryIndexFloorRequest{BlockchainID: f.network, Index: 3,
		Operator: "bob", Reason: "nothing issued after the point"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := AcceptRecovery(ctx, f.db, AcceptRecoveryRequest{Operator: "bob", Reason: "decided"}); err != nil {
		t.Fatalf("accept: %v", err)
	}
	_, err := f.reject(t, payout)
	requireDoorRefusal(t, err, FailPayoutPaidAfterThePoint)
	if paid, err := paidByAsRuntime(t, f.db, payout, paidHash); err != nil || paid.Status != "confirmed" {
		t.Fatalf("the button = %+v, %v; want the payout confirmed on the recorded transfer", paid, err)
	}
}
