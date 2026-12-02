package ops

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/depositrecon"
	"fiatless/internal/testutil"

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

func (f *gapFixture) reverse(t *testing.T, request ReverseGapCreditRequest) (ReversedGapCredit, bool, error) {
	t.Helper()
	var result ReversedGapCredit
	var reversed bool
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		result, reversed, err = ReverseGapCredit(context.Background(), runtime, request)
	})
	return result, reversed, err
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

// C-08's door: a gap credited with no transaction stays counted beside the decoder's record of it; the door posts the
// exact reversal of the credit, and the next comparison finds the chain and the ledger agreeing.
func TestTheReversalDoorTakesBackACreditTheLedgerCountsAgain(t *testing.T) {
	f := seedDepositGap(t)
	alarm := f.creditDecodedAgain(t)
	request := ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.incident, Amount: "3", Operator: "alice",
		Reason: reversalReason}
	done, reversed, err := f.reverse(t, request)
	if err != nil || !reversed || done.Amount != "3" || done.CreditID != f.incident || done.IncidentID != alarm {
		t.Fatalf("reverse = %+v, %v, %v; want the 3 reversed", done, reversed, err)
	}
	if got := f.count(t, `
		SELECT count(*) FROM deposit_gap_incidents AS gap
		  JOIN project_asset_postings AS reversal
		    ON reversal.id = gap.reversal_posting_id AND reversal.reverses_posting_id = gap.posting_id
		  JOIN audit_events AS audit ON audit.id = reversal.audit_event_id
		 WHERE gap.id = ? AND gap.status = 'superseded' AND reversal.direction = 'debit' AND reversal.amount = 3
		   AND audit.action = 'deposit_gap.credit_reversed' AND audit.actor_id = 'cli:alice' AND audit.id = ?
		   AND audit.metadata ->> 'ledger_above_chain_incident_id' = ?`,
		f.incident, done.AuditEventID, alarm.String()); got != 1 {
		t.Fatal("the credit is not superseded by one audited reversal of it")
	}
	if got := f.ledgerAtAlarm(t, alarm); got != "8" {
		t.Fatalf("the next comparison reads the ledger at %s, want the chain's 8", got)
	}
	testutil.CreditReversedOnce(t, f.db, f.incident, depositrecon.ReversedByOperator, nil)
	again, reversed, err := f.reverse(t, request)
	if err != nil || reversed || again.PostingID != done.PostingID || again.AuditEventID != done.AuditEventID {
		t.Fatalf("a second call = %+v, %v, %v; want the first reversal back", again, reversed, err)
	}
	if got := f.count(t, `SELECT count(*) FROM project_asset_postings WHERE source_type = 'reversal'`); got != 1 {
		t.Fatalf("%d reversals after a second call, want 1", got)
	}
	testutil.CreditReversedOnce(t, f.db, f.incident, depositrecon.ReversedByOperator, nil)
}

// The credit door's guards, and the alarm's own: each refusal reverses nothing.
func TestTheReversalDoorRefusesWhatIsNotAnExactRepeat(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest
		code    string
	}{
		"the alarm counts another amount": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.incident, Amount: "2"}
		}, DepositGapChanged},
		"the alarm is not the whole credit": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			testutil.MustExec(t, f.db, `UPDATE deposit_gap_incidents SET ledger_balance = 10, delta = -2 WHERE id = ?`,
				alarm)
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.incident, Amount: "2"}
		}, GapCreditOtherAmount},
		"the incident is a deposit gap": {func(t *testing.T, f *gapFixture, _ uuid.UUID) ReverseGapCreditRequest {
			return ReverseGapCreditRequest{IncidentID: f.openGapOnToken(t), CreditID: f.incident, Amount: "3"}
		}, GapCreditNotAlarm},
		"the alarm closed": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			testutil.MustExec(t, f.db, `UPDATE deposit_gap_incidents SET status = 'resolved', closed_at = clock_timestamp()
				WHERE id = ?`, alarm)
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.incident, Amount: "3"}
		}, DepositGapNotOpen},
		"the credit is still open": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.openGapOnToken(t), Amount: "3"}
		}, GapCreditNotCredited},
		"the credit is another asset's": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			token := f.openGapOnToken(t)
			testutil.MustExec(t, f.db, `UPDATE deposit_gap_incidents SET chain_balance = 5, ledger_balance = 0
				WHERE id = ?`, token)
			if _, credited, err := f.credit(t, f.request(t, token, "5", "")); err != nil || !credited {
				t.Fatalf("credit the token gap: %v, %v", credited, err)
			}
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: token, Amount: "3"}
		}, GapCreditElsewhere},
		"the ledger moved since the alarm was read": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			f.confirmedDeposit(t, 5, "1")
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.incident, Amount: "3"}
		}, DepositGapChanged},
		"a movement at the alarm's block is still confirming": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			f.recordDeposit(t, 5, "1", false)
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.incident, Amount: "3"}
		}, DepositGapChanged},
		"a spend at the address names no wallet": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			// Written beside an accept before migration 105: the spend names no wallet.
			f.confirmedDeposit(t, 4, "-3")
			testutil.WithTriggersDisabled(t, f.db, "chain_effects", func(tx *gorm.DB) {
				testutil.MustExec(t, tx, `UPDATE chain_effects SET wallet_id = NULL WHERE amount < 0`)
			})
			testutil.MustExec(t, f.db, `UPDATE deposit_gap_incidents SET chain_balance = 5, ledger_balance = 8, delta = -3
				WHERE id = ?`, alarm)
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.incident, Amount: "3"}
		}, DepositGapUncountedSpend},
		"the block the alarm was read at left the chain": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			testutil.MustExec(t, f.db, `UPDATE chain_blocks SET status = 'orphaned' WHERE blockchain_id = ? AND position = 5`,
				f.network)
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.incident, Amount: "3"}
		}, DepositGapOrphaned},
		"a reorg froze the account": {func(t *testing.T, f *gapFixture, alarm uuid.UUID) ReverseGapCreditRequest {
			testutil.MustExec(t, f.db, `UPDATE project_asset_accounts SET status = 'frozen', status_reason_code = 'reorg_case',
				lock_version = lock_version + 1 WHERE blockchain_id = ? AND chain_asset_id = ?`, f.network, f.native)
			return ReverseGapCreditRequest{IncidentID: alarm, CreditID: f.incident, Amount: "3"}
		}, DepositGapAccountFrozen},
	} {
		t.Run(name, func(t *testing.T) {
			f := seedDepositGap(t)
			alarm := f.creditDecodedAgain(t)
			request := tc.prepare(t, f, alarm)
			request.Operator, request.Reason = "alice", reversalReason
			_, reversed, err := f.reverse(t, request)
			var refusal *DepositGapRefusal
			if reversed || !errors.As(err, &refusal) || refusal.Code != tc.code ||
				!strings.Contains(refusal.Message, "nothing was reversed") {
				t.Fatalf("reverse = %v (reversed %v), want the %s refusal", err, reversed, tc.code)
			}
			if got := f.count(t, `SELECT count(*) FROM project_asset_postings WHERE source_type = 'reversal'`) +
				f.count(t, `SELECT count(*) FROM deposit_gap_incidents WHERE status = 'superseded'`); got != 0 {
				t.Fatalf("a refused reversal wrote %d rows", got)
			}
		})
	}
	t.Run("no such alarm", func(t *testing.T) {
		f := seedDepositGap(t)
		if _, _, err := f.reverse(t, ReverseGapCreditRequest{IncidentID: uuid.New(), CreditID: f.incident,
			Amount: "3", Operator: "alice", Reason: reversalReason}); !errors.Is(err, ErrDepositGapNotFound) {
			t.Fatalf("error = %v, want not found", err)
		}
	})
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
			INSERT INTO project_asset_postings (
				id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
				source_type, audit_event_id, reverses_posting_id, created_by, effective_at, created_at
			) SELECT gen_random_uuid(), posting.project_asset_account_id, posting.blockchain_id, posting.chain_asset_id,
			         'debit', posting.amount, posting.raw_amount, 'reversal', 'reversal', ?, posting.id, 'someone',
			         clock_timestamp(), clock_timestamp()
			    FROM project_asset_postings AS posting WHERE posting.id = ?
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
	other, _ := f.adjustment(t, f.native, "3")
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
				"a superseded deposit gap keeps its credit as it was", []any{reversal, f.incident}},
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
	testutil.MustExec(t, confirmation, `SELECT 1 FROM project_asset_accounts WHERE blockchain_id = ? AND chain_asset_id = ?
		FOR UPDATE`, f.network, f.native)
	done := make(chan error, 1)
	go func() {
		_, _, err := ReverseGapCredit(context.Background(), f.db, ReverseGapCreditRequest{IncidentID: alarm,
			CreditID: f.incident, Amount: "3", Operator: "alice", Reason: reversalReason})
		done <- err
	}()
	// The door waits on a lock the confirmation holds.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int64
		if err := f.db.Raw(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND pid <> pg_backend_pid()`).
			Row().Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the door never waited on the confirmation's lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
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
