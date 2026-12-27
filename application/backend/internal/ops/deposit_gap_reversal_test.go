package ops

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const reversalReason = "the fixed decoder recorded the internal transfer the credit covered"

// The gap of 3 credited with no transaction, then the 3 decoded at block 4 after all: the ledger counts 11 where the
// chain holds 8, and the comparison raised the alarm. Returns the alarm.
func (f *gapFixture) creditDecodedAgain(t *testing.T) uuid.UUID {
	t.Helper()
	if _, credited, err := f.credit(t, f.request(t, f.incident, "3", "")); err != nil || !credited {
		t.Fatalf("credit the gap: %v, %v", credited, err)
	}
	f.confirmedDeposit(t, 4, "3")
	return f.openGap(t, "ledger_above_chain", "8", "11")
}

// The person's own row, as the console writes it before it calls.
func (f *gapFixture) reversalRequest(t *testing.T, alarm, credit uuid.UUID, excess string) ReverseGapCreditRequest {
	t.Helper()
	return ReverseGapCreditRequest{IncidentID: alarm, CreditID: credit, ExpectedExcess: excess,
		ConsoleDoor: consoleDoor(t, f.db, gapReversalConsoleAction, "deposit_gap_incident", alarm.String(),
			map[string]any{"credit_id": credit.String(), "expected_excess": excess, "reason": reversalReason})}
}

func (f *gapFixture) reverse(t *testing.T, alarm, credit uuid.UUID, excess string) (ReversedGapCredit, error) {
	t.Helper()
	request := f.reversalRequest(t, alarm, credit, excess)
	return asRuntime(t, f.db, func(runtime *gorm.DB) (ReversedGapCredit, error) {
		return ReverseGapCredit(context.Background(), runtime, request)
	})
}

// A credited gap of 5 of another asset at the same address.
func (f *gapFixture) creditedToken(t *testing.T) uuid.UUID {
	t.Helper()
	token := f.openGapOnToken(t)
	testutil.MustExec(t, f.db, `UPDATE deposit_gap_incidents SET chain_balance = 5, ledger_balance = 0
		WHERE id = ?`, token)
	if _, credited, err := f.credit(t, f.request(t, token, "5", "")); err != nil || !credited {
		t.Fatalf("credit the token gap: %v, %v", credited, err)
	}
	return token
}

// The ledger at the alarm's block, as the next comparison reads it.
func (f *gapFixture) ledgerAtAlarm(t *testing.T, alarm uuid.UUID) string {
	t.Helper()
	var now struct {
		Ledger string `gorm:"column:ledger"`
	}
	if err := f.db.Raw(depositrecon.LedgerAtGapSQL, alarm).Scan(&now).Error; err != nil {
		t.Fatal(err)
	}
	return strings.TrimRight(strings.TrimRight(now.Ledger, "0"), ".")
}

// A gap credited with no transaction stays counted beside the decoder's record of it; the door posts the
// exact reversal of the credit, and the next comparison finds the chain and the ledger agreeing.
func TestTheReversalDoorTakesBackACreditTheLedgerCountsAgain(t *testing.T) {
	f := seedDepositGap(t)
	alarm := f.creditDecodedAgain(t)
	done, err := f.reverse(t, alarm, f.incident, "3")
	if err != nil || done.Amount != "3" || done.CreditID != f.incident {
		t.Fatalf("reverse = %+v, %v; want the 3 reversed", done, err)
	}
	if got := f.count(t, `
		SELECT count(*) FROM deposit_gap_incidents AS gap
		  JOIN ledger_postings AS reversal
		    ON reversal.id = gap.reversal_posting_id AND reversal.reverses_posting_id = gap.posting_id
		  JOIN audit_events AS audit ON audit.id = reversal.audit_event_id
		 WHERE gap.id = ? AND gap.status = 'superseded' AND reversal.direction = 'debit' AND reversal.amount = 3
		   AND audit.action = 'deposit_gap.credit_reversed' AND audit.actor_id = 'owner@example.test' AND audit.id = ?
		   AND audit.metadata ->> 'ledger_above_chain_incident_id' = ?`,
		f.incident, done.AuditEventID, alarm.String()); got != 1 {
		t.Fatal("the credit is not superseded by one audited reversal of it")
	}
	if got := f.ledgerAtAlarm(t, alarm); got != "8" {
		t.Fatalf("the next comparison reads the ledger at %s, want the chain's 8", got)
	}
	testutil.CreditReversedOnce(t, f.db, f.incident, depositrecon.ReversedByOperator, nil)
	_, err = f.reverse(t, alarm, f.incident, "3")
	requireRefusalSaying(t, err, GapCreditNotCredited, "already taken back")
	if got := f.count(t, `SELECT count(*) FROM ledger_postings WHERE source_type = 'reversal'`); got != 1 {
		t.Fatalf("%d reversals after a second call, want 1", got)
	}
	testutil.CreditReversedOnce(t, f.db, f.incident, depositrecon.ReversedByOperator, nil)
	if rows := f.consoleOutflow(t, alarm); len(rows) != 1 || rows[0].CreditID != nil {
		t.Fatalf("the console still offers %+v, want no credit left to take back", rows)
	}
}

// The credit door's guards, and the alarm's own: each refusal reverses nothing.
func TestTheReversalDoorRefusesWhatIsNotAnExactRepeat(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest
		code    string
	}{
		"the alarm counts another amount": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.incident, ExpectedExcess: "2"}
		}, DepositGapChanged},
		"the incident is a deposit gap": {func(t *testing.T, f *gapFixture, _ uuid.UUID) ReverseGapCreditRequest {
			return ReverseGapCreditRequest{IncidentID: f.openGapOnToken(t), CreditID: f.incident, ExpectedExcess: "3"}
		}, GapCreditNotAlarm},
		"the alarm closed": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			testutil.MustExec(t, f.db, `UPDATE deposit_gap_incidents SET status = 'resolved', closed_at = clock_timestamp()
				WHERE id = ?`, alarm)
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.incident, ExpectedExcess: "3"}
		}, DepositGapNotOpen},
		"the credit is still open": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.openGapOnToken(t), ExpectedExcess: "3"}
		}, GapCreditNotCredited},
		"the credit is another asset's": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.creditedToken(t), ExpectedExcess: "3"}
		}, GapCreditElsewhere},
		"the credit is another address's": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			another, address := uuid.New(), "0x00000000000000000000000000000000000000A2"
			testutil.MustExec(t, f.db, `
				INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
				SELECT ?, ?, meta_id, 2, 'm/44h/60h/0h/0/2', now(), now() FROM wallets WHERE id = ?`,
				another, address, f.deposit)
			testutil.MustExec(t, f.db, `
				INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, actual_address_type, address, status,
				       history_sync_status, history_sync_completed_at, requested_by)
				VALUES (?, ?, ?, 'another-customer', 'default', ?, 'active', 'completed', now(), 'gap test')`,
				another, f.network, another, address)
			testutil.WithTriggersDisabled(t, f.db, "deposit_gap_incidents", func(tx *gorm.DB) {
				testutil.MustExec(t, tx, `UPDATE deposit_gap_incidents SET deposit_wallet_id = ? WHERE id = ?`, another, alarm)
			})
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.incident, ExpectedExcess: "3"}
		}, GapCreditElsewhere},
		"the ledger moved since the alarm was read": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			f.confirmedDeposit(t, 5, "1")
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.incident, ExpectedExcess: "3"}
		}, DepositGapChanged},
		"a movement at the alarm's block is still confirming": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			f.recordMovement(t, 5, "1", false, f.native)
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.incident, ExpectedExcess: "3"}
		}, DepositGapChanged},
		"a spend at the address names no wallet": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			// The alarm still counts the credit twice; beside it a spend names no wallet.
			f.confirmedDeposit(t, 4, "-3")
			testutil.WithTriggersDisabled(t, f.db, "chain_effects", func(tx *gorm.DB) {
				testutil.MustExec(t, tx, `UPDATE chain_effects SET wallet_id = NULL WHERE amount < 0`)
			})
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.incident, ExpectedExcess: "3"}
		}, DepositGapUncountedSpend},
		"what named no wallet before the address was allocated spent more": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			f.spendAt(t, 4, "-3", false, f.native)
			testutil.WithTriggersDisabled(t, f.db, "deposit_wallets", func(tx *gorm.DB) {
				testutil.MustExec(t, tx, `UPDATE deposit_wallets SET history_floor_position = 5 WHERE id = ?`, f.deposit)
			})
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.incident, ExpectedExcess: "3"}
		}, DepositGapUncountedSpend},
		"the block the alarm was read at left the chain": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			testutil.MustExec(t, f.db, `UPDATE chain_blocks SET status = 'orphaned' WHERE blockchain_id = ? AND position = 5`,
				f.network)
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.incident, ExpectedExcess: "3"}
		}, DepositGapOrphaned},
		"a payout of the asset is off the chain": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			f.payoutOffChain(t)
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.incident, ExpectedExcess: "3"}
		}, DepositGapPayoutOffChain},
	} {
		t.Run(name, func(t *testing.T) {
			f := seedDepositGap(t)
			alarm := f.creditDecodedAgain(t)
			request := tc.prepare(t, f, alarm)
			_, err := f.reverse(t, request.IncidentID, request.CreditID, request.ExpectedExcess)
			requireRefusalSaying(t, err, tc.code, "nothing was reversed")
			if got := f.count(t, `SELECT count(*) FROM ledger_postings WHERE source_type = 'reversal'`) +
				f.count(t, `SELECT count(*) FROM deposit_gap_incidents WHERE status = 'superseded'`); got != 0 {
				t.Fatalf("a refused reversal wrote %d rows", got)
			}
		})
	}
	t.Run("money left the address", func(t *testing.T) {
		f := seedDepositGap(t)
		if _, credited, err := f.credit(t, f.request(t, f.incident, "3", "")); err != nil || !credited {
			t.Fatalf("credit the gap: %v, %v", credited, err)
		}
		_, err := f.reverse(t, f.openGap(t, "ledger_above_chain", "7", "8"), f.incident, "1")
		requireRefusalSaying(t, err, GapCreditOtherAmount, "1 left it in no recorded transaction")
	})
	t.Run("no such alarm, no such credit", func(t *testing.T) {
		f := seedDepositGap(t)
		alarm := f.creditDecodedAgain(t)
		for _, ids := range [][2]uuid.UUID{{uuid.New(), f.incident}, {alarm, uuid.New()}} {
			if _, err := f.reverse(t, ids[0], ids[1], "3"); !errors.Is(err, ErrConsoleDoorNotFound) {
				t.Fatalf("error = %v, want not found", err)
			}
		}
	})
	t.Run("no excess, or the alarm as its own credit", func(t *testing.T) {
		f := seedDepositGap(t)
		for _, request := range []struct {
			credit uuid.UUID
			excess string
		}{{uuid.New(), "0"}, {uuid.New(), "-3"}, {uuid.New(), "three"}, {f.incident, "3"}, {uuid.Nil, "3"}} {
			if _, err := f.reverse(t, f.incident, request.credit, request.excess); !errors.Is(err, ErrInvalidConsoleDoor) {
				t.Fatalf("%+v = %v, want an invalid request", request, err)
			}
		}
	})
}

func requireRefusalSaying(t *testing.T, err error, code, says string) {
	t.Helper()
	requireDoorRefusal(t, err, code)
	if !strings.Contains(err.Error(), says) {
		t.Fatalf("the door answered %v, want it to say %q", err, says)
	}
}

// The exact reversal of posting, under an audit row of its own.
func (f *gapFixture) reverseByHand(t *testing.T, posting uuid.UUID) uuid.UUID {
	t.Helper()
	var reversal uuid.UUID
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		audit, err := recordAuditTx(tx, auditEntry{Operator: "someone", Action: "test.reversal", TargetType: "test",
			TargetID: posting.String()})
		if err != nil {
			return err
		}
		return tx.Raw(`
			INSERT INTO ledger_postings (
				id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
				source_type, audit_event_id, reverses_posting_id, created_by, effective_at, created_at
			) SELECT gen_random_uuid(), posting.ledger_account_id, posting.blockchain_id, posting.chain_asset_id,
			         'debit', posting.amount, 'reversal', 'reversal', ?, posting.id, 'someone',
			         clock_timestamp(), clock_timestamp()
			    FROM ledger_postings AS posting WHERE posting.id = ?
			RETURNING id`, audit, posting).Row().Scan(&reversal)
	}); err != nil {
		t.Fatalf("reverse posting %s by hand: %v", posting, err)
	}
	return reversal
}

// Superseded is the credit's last state, reached only by the reversal of its own credit, with the credit kept.
func TestTheSchemaSupersedesACreditOnlyByItsReversal(t *testing.T) {
	f := seedDepositGap(t)
	alarm := f.creditDecodedAgain(t)
	other, _ := f.adjustment(t, f.native, "3", true)
	var credit uuid.UUID
	if err := f.db.Raw(`SELECT posting_id FROM deposit_gap_incidents WHERE id = ?`, f.incident).Row().Scan(&credit); err != nil {
		t.Fatal(err)
	}
	reversal, otherReversal := f.reverseByHand(t, credit), f.reverseByHand(t, other)
	supersede := `UPDATE deposit_gap_incidents SET status = 'superseded', reversal_posting_id = ? WHERE id = ?`
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for _, tc := range []struct {
			name, statement, state, message string
			args                            []any
		}{
			{"superseded by another posting", supersede, "23514",
				"a deposit gap is superseded only by the reversal of its credit", []any{other, f.incident}},
			{"superseded by another posting's reversal", supersede, "23514",
				"a deposit gap is superseded only by the reversal of its credit", []any{otherReversal, f.incident}},
			{"superseded with its credit rewritten", `UPDATE deposit_gap_incidents SET status = 'superseded',
				reversal_posting_id = ?, credit_reason = 'another' WHERE id = ?`, "55000",
				"a superseded one its credit too", []any{reversal, f.incident}},
			{"an open gap superseded", supersede, "55000", "only a credited deposit gap is superseded",
				[]any{reversal, alarm}},
			{"an open gap linked to a reversal", `UPDATE deposit_gap_incidents SET reversal_posting_id = ? WHERE id = ?`,
				"23514", "ck_deposit_gap_incidents_superseded", []any{reversal, alarm}},
		} {
			if err := runtime.Exec(tc.statement, tc.args...).Error; !refusedAs(err, tc.state, tc.message) {
				t.Errorf("%s: error = %v, want %s %q", tc.name, err, tc.state, tc.message)
			}
		}
		// The control: its own reversal supersedes it, so each refusal above is its one difference.
		if err := runtime.Exec(supersede, reversal, f.incident).Error; err != nil {
			t.Fatalf("the credit's own reversal was refused: %v", err)
		}
		for _, tc := range []struct{ name, statement string }{
			{"credited again", `UPDATE deposit_gap_incidents SET status = 'credited', reversal_posting_id = NULL
				WHERE id = ?`},
			{"its credit rewritten", `UPDATE deposit_gap_incidents SET credit_reason = 'another' WHERE id = ?`},
		} {
			if err := runtime.Exec(tc.statement, f.incident).Error; !refusedAs(err, "55000", "is already superseded") {
				t.Errorf("%s: error = %v, want the superseded gap kept", tc.name, err)
			}
		}
	})
}

// A confirmation that posts the movement holds the asset's account, then locks the credited gap to supersede it. The
// door takes the account before the gaps too, so the two wait on each other in one order and neither deadlocks.
func TestTheReversalDoorTakesTheAccountBeforeTheGaps(t *testing.T) {
	f := seedDepositGap(t)
	alarm := f.creditDecodedAgain(t)
	confirmation := f.db.Begin()
	defer confirmation.Rollback()
	testutil.MustExec(t, confirmation, `SELECT 1 FROM ledger_accounts WHERE blockchain_id = ? AND chain_asset_id = ?
		FOR UPDATE`, f.network, f.native)
	done, request := make(chan error, 1), f.reversalRequest(t, alarm, f.incident, "3")
	go func() {
		_, err := ReverseGapCredit(context.Background(), f.db, request)
		done <- err
	}()
	testutil.WaitForLockWait(t, f.db, "ledger_accounts")
	if err := confirmation.Exec(`SELECT 1 FROM deposit_gap_incidents WHERE id = ? FOR UPDATE`, f.incident).Error; err != nil {
		t.Fatalf("the confirmation locking the credited gap: %v", err)
	}
	if err := confirmation.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the door after the confirmation: %v", err)
	}
}

// An alarm that closes while the door waits is judged closed: the comparison holds the address, a confirmation the gap.
func TestTheReversalDoorWaitsForWhoeverClosesTheAlarm(t *testing.T) {
	for name, hold := range map[string]func(tx *gorm.DB, f *gapFixture, alarm uuid.UUID) error{
		"a comparison": func(tx *gorm.DB, f *gapFixture, _ uuid.UUID) error { return depositrecon.LockWallet(tx, f.deposit) },
		"a confirmation": func(tx *gorm.DB, _ *gapFixture, alarm uuid.UUID) error {
			return tx.Exec(`SELECT 1 FROM deposit_gap_incidents WHERE id = ? FOR UPDATE`, alarm).Error
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := seedDepositGap(t)
			alarm := f.creditDecodedAgain(t)
			closing := f.db.Begin()
			defer closing.Rollback()
			if err := hold(closing, f, alarm); err != nil {
				t.Fatal(err)
			}
			done, request := make(chan error, 1), f.reversalRequest(t, alarm, f.incident, "3")
			go func() {
				_, err := ReverseGapCredit(context.Background(), f.db, request)
				done <- err
			}()
			testutil.WaitForLockWait(t, f.db, "")
			testutil.MustExec(t, closing, `UPDATE deposit_gap_incidents SET status = 'resolved', closed_at = clock_timestamp()
				WHERE id = ?`, alarm)
			if err := closing.Commit().Error; err != nil {
				t.Fatal(err)
			}
			requireRefusalSaying(t, <-done, DepositGapNotOpen, "nothing was reversed")
		})
	}
}
