package confirmationworker

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// A login as fiatless_runtime of its own, for a second actor in a race.
func runtimeConnection(t *testing.T, owner *gorm.DB) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, owner, testutil.PostgresRuntimeRole)), &gorm.Config{})
	if err != nil {
		t.Fatalf("open a runtime connection: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

// pg_stat_activity hides another role's wait events from the schema owner; pg_locks does not.
func waitForBlockedSession(t *testing.T, db *gorm.DB) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int64
		if err := db.Raw(`
			SELECT count(*) FROM pg_locks AS lock JOIN pg_stat_activity AS session ON session.pid = lock.pid
			 WHERE NOT lock.granted AND session.datname = current_database()`).Row().Scan(&waiting); err != nil {
			t.Fatalf("read pg_locks: %v", err)
		}
		if waiting > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("nothing waited behind the held transaction")
}

func (f unrequestedFixture) incident(t *testing.T, deposit, asset uuid.UUID, status string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := f.db.Raw(`
		SELECT id FROM unrequested_arrival_incidents
		 WHERE deposit_wallet_id = ? AND chain_asset_id = ? AND status = ?
		 ORDER BY detected_at DESC LIMIT 1`, deposit, asset, status).Row().Scan(&id); err != nil {
		t.Fatalf("find the %s incident: %v", status, err)
	}
	return id
}

// The door, for an operator who reads the incident's amount just before.
func (f unrequestedFixture) resolve(
	t *testing.T, incident uuid.UUID, outcome string,
) (resolved ops.ResolvedArrival, decided bool, err error) {
	t.Helper()
	return f.resolveSeen(t, incident, outcome,
		f.scalar(t, `SELECT trim_scale(amount)::text FROM unrequested_arrival_incidents WHERE id = ?`, incident))
}

// The door as the runtime role, for an operator who saw amount.
func (f unrequestedFixture) resolveSeen(
	t *testing.T, incident uuid.UUID, outcome, amount string,
) (resolved ops.ResolvedArrival, decided bool, err error) {
	t.Helper()
	review := arrivalReview(t, f.db, incident)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		resolved, decided, err = ops.ResolveArrival(t.Context(), runtime, ops.ResolveArrivalRequest{
			IncidentID: incident, Outcome: outcome, ExpectedAmount: amount, Review: review, Operator: "operator:alice",
			Reason: "checked on an explorer",
		})
	})
	return resolved, decided, err
}

// The review the incident query prints now, as the operator copies it; a well-formed one for an unknown incident.
func arrivalReview(t *testing.T, db *gorm.DB, incident uuid.UUID) string {
	t.Helper()
	var review string
	if err := db.Raw(`
		SELECT COALESCE((SELECT unrequested_arrival_review(deposit_wallet_id, chain_asset_id)
		                   FROM unrequested_arrival_incidents WHERE id = ?), '0000000000000000')`, incident).
		Row().Scan(&review); err != nil {
		t.Fatalf("read the incident's review: %v", err)
	}
	return review
}

// The token's chain-effect postings: "amount direction", by amount.
func (f unrequestedFixture) tokenPostings(t *testing.T) []string {
	t.Helper()
	var rows []string
	if err := f.db.Raw(`
		SELECT trim_scale(amount)::text || ' ' || direction FROM ledger_postings
		 WHERE chain_asset_id = ? AND source_type = 'chain_effect' ORDER BY amount`, f.token).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

func requireArrivalRefusal(t *testing.T, err error, code string) {
	t.Helper()
	var refusal *ops.UnrequestedArrivalRefusal
	if !errors.As(err, &refusal) || refusal.Code != code {
		t.Fatalf("error = %v, want the %s refusal", err, code)
	}
}

// The decision: C's token becomes requested, the worker posts the payment once, the merchant is told,
// getTransaction answers, and a deposit of it now is an ordinary one. A second accept changes nothing.
func TestAcceptingAnUnrequestedArrivalCreditsTheCustomerOnce(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	paidC := f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 250_000_000)}, nil))
	incident := f.incident(t, f.depositC, f.token, "open")
	review := arrivalReview(t, f.db, incident)

	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		resolved, decided, err := ops.ResolveArrival(t.Context(), runtime, ops.ResolveArrivalRequest{IncidentID: incident,
			Outcome: ops.ArrivalAccept, ExpectedAmount: "250", Review: review, Operator: "operator:alice",
			Reason: "paid the token for an ether invoice"})
		if err != nil || !decided || resolved.Status != "accepted" {
			t.Fatalf("accept = %+v, decided %t, %v", resolved, decided, err)
		}
	})
	if got, want := f.arrivals(t), []string{"customer-c3 token 250 accepted"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}
	if decided := f.scalar(t, `
		SELECT incident.decided_by || ' | ' || incident.decision_reason || ' | ' || audit.actor_id || ' | ' || audit.action
		  FROM unrequested_arrival_incidents AS incident JOIN audit_events AS audit ON audit.id = incident.audit_event_id
		 WHERE incident.id = ?`, incident); decided !=
		"operator:alice | paid the token for an ether invoice | operator:alice | unrequested_arrival.accepted" {
		t.Fatalf("the decision records %q", decided)
	}
	if requested := f.scalar(t, `SELECT count(*)::text FROM deposit_wallet_requested_assets
	                               WHERE deposit_wallet_id = ? AND chain_asset_id = ?`, f.depositC, f.token); requested != "1" {
		t.Fatalf("C's requested rows for the token = %s, want 1", requested)
	}

	// The worker's late claim posts it and tells the merchant, once however often it runs.
	f.drain(t, f.block(t, 100))
	f.drain(t, f.block(t, 100))
	if got, want := f.tokenPostings(t), []string{"250 credit"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("token postings = %q, want %q", got, want)
	}
	confirmed := transactionEvents(t, lateLinkFixture{db: f.db, transactionID: paidC}, "transaction.confirmed")
	want := []namedCredit{{WalletID: f.depositC.String(), ExternalID: "customer-c3", AssetID: f.token.String(),
		Amount: "250"}}
	if len(confirmed) != 1 || !reflect.DeepEqual(confirmed[0].Credits, want) {
		t.Fatalf("transaction.confirmed = %+v, want one naming C with 250", confirmed)
	}
	store, err := repositories.NewSQLExternalAPIStore(f.db, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if record, err := store.GetTransaction(t.Context(), paidC); err != nil || !reflect.DeepEqual(restWallets(record), want) {
		t.Fatalf("getTransaction = %+v, %v; want C with 250", record, err)
	}

	if again, decided, err := f.resolve(t, incident, ops.ArrivalAccept); err != nil || decided ||
		again.AuditEventID == uuid.Nil {
		t.Fatalf("a second accept = %+v, decided %t, %v; want the first decision and nothing written", again, decided, err)
	}
	if audits := f.scalar(t, `SELECT count(*)::text FROM audit_events WHERE target_id = ?`, incident.String()); audits != "1" {
		t.Fatalf("audit rows = %s, want 1", audits)
	}

	// Requested now: the next payment of it is an ordinary deposit.
	f.confirmPayment(t, f.payAt(t, 101, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 5_000_000)}, nil))
	if got, want := f.tokenPostings(t), []string{"5 credit", "250 credit"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after a requested deposit, token postings = %q, want %q", got, want)
	}
	if got, want := f.arrivals(t), []string{"customer-c3 token 250 accepted"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after a requested deposit, incidents = %q, want %q", got, want)
	}
}

// The block the fixture wrote at position.
func (f unrequestedFixture) block(t *testing.T, position int64) canonical.BlockReference {
	t.Helper()
	var block struct {
		ID   uuid.UUID `gorm:"column:id"`
		Hash string    `gorm:"column:block_hash"`
	}
	if err := f.db.Raw(`SELECT id, block_hash FROM chain_blocks
	                     WHERE blockchain_id = ? AND position = ? AND status = 'canonical'`, f.blockchainID, position).
		Scan(&block).Error; err != nil || block.ID == uuid.Nil {
		t.Fatalf("load block %d: %v", position, err)
	}
	return canonical.BlockReference{ID: &block.ID, Position: position, Hash: block.Hash}
}

// Dismissing credits nothing, and only money that arrives after it opens a new incident.
func TestDismissingCreditsNothingAndOnlyNewMoneyOpensAgain(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	f.confirmPayment(t, f.transferAt(t, 100, f.stranger, f.customerD, "1000000000000000000"))
	first := f.incident(t, f.depositD, f.native, "open")
	if dismissed, decided, err := f.resolve(t, first, ops.ArrivalDismiss); err != nil || !decided ||
		dismissed.Status != "dismissed" || dismissed.Amount != "1" {
		t.Fatalf("dismiss = %+v, decided %t, %v", dismissed, decided, err)
	}
	if _, decided, err := f.resolve(t, first, ops.ArrivalDismiss); err != nil || decided {
		t.Fatalf("a second dismiss: decided %t, %v; want the first decision", decided, err)
	}
	f.drain(t, f.block(t, 100))
	if postings := f.scalar(t, `SELECT count(*)::text FROM ledger_postings WHERE chain_asset_id = ?`,
		f.native); postings != "0" {
		t.Fatalf("a dismissed arrival posted %s", postings)
	}

	f.confirmPayment(t, f.transferAt(t, 101, f.stranger, f.customerD, "250000000000000000"))
	if got, want := f.arrivals(t), []string{"customer-d4 native 0.25 open", "customer-d4 native 1 dismissed"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}
	// An acceptance credits everything there, the dismissed part too; its audit names the 0.25 the operator saw.
	accepted, _, err := f.resolve(t, f.incident(t, f.depositD, f.native, "open"), ops.ArrivalAccept)
	if err != nil || accepted.Amount != "1.25" {
		t.Fatalf("accept = %+v, %v; want 1.25", accepted, err)
	}
	if audited := f.scalar(t, `SELECT (metadata ->> 'amount') || ' ' || (metadata ->> 'expected_amount')
	                            FROM audit_events WHERE id = ?`, accepted.AuditEventID); audited != "1.25 0.25" {
		t.Fatalf("the accept's audit records amount and expected amount %q, want \"1.25 0.25\"", audited)
	}
	f.drain(t, f.block(t, 101))
	if credited := f.scalar(t, `SELECT trim_scale(sum(amount))::text FROM ledger_postings
	                             WHERE chain_asset_id = ? AND direction = 'credit'`, f.native); credited != "1.25" {
		t.Fatalf("credited %s, want 1.25", credited)
	}
}

// Each refusal names why; a stale incident with nothing left is resolved, so the alert clears.
func TestTheArrivalDoorRefusesWhatItCannotDecide(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	f.confirmPayment(t, f.transferAt(t, 100, f.stranger, f.customerD, "1000000000000000000"))
	dismissed := f.incident(t, f.depositD, f.native, "open")
	if _, _, err := f.resolve(t, dismissed, ops.ArrivalDismiss); err != nil {
		t.Fatal(err)
	}
	_, _, err := f.resolve(t, dismissed, ops.ArrivalAccept)
	requireArrivalRefusal(t, err, ops.ArrivalNotOpen)

	paid := f.payAt(t, 101, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 9_000_000)}, nil)
	f.confirmPayment(t, paid)
	open := f.incident(t, f.depositC, f.token, "open")
	mustExec(t, f.db, `UPDATE chain_assets SET deposit_enabled = false WHERE id = ?`, f.token)
	_, _, err = f.resolve(t, open, ops.ArrivalAccept)
	requireArrivalRefusal(t, err, ops.ArrivalNotDepositable)

	// Orphaned behind the worker's back: the count reads nothing left.
	mustExec(t, f.db, `UPDATE chain_events SET status = 'orphaned' WHERE chain_transaction_id =
	                    (SELECT id FROM chain_transactions WHERE tx_hash = ?)`, paid.TxHash)
	_, _, err = f.resolve(t, open, ops.ArrivalDismiss)
	requireArrivalRefusal(t, err, ops.ArrivalNotOpen)
	if got, want := f.arrivals(t), []string{"customer-c3 token 9 resolved", "customer-d4 native 1 dismissed"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}

	if _, _, err := f.resolveSeen(t, uuid.New(), ops.ArrivalAccept, "1"); !errors.Is(err, ops.ErrUnrequestedArrivalNotFound) {
		t.Fatalf("an unknown incident: %v, want ErrUnrequestedArrivalNotFound", err)
	}
	if _, _, err := f.resolve(t, open, "credit"); !errors.Is(err, ops.ErrInvalidUnrequestedArrival) {
		t.Fatalf("an unknown decision: %v, want ErrInvalidUnrequestedArrival", err)
	}
	for _, amount := range []string{"", "0", "nine"} {
		if _, _, err := f.resolveSeen(t, open, ops.ArrivalDismiss, amount); !errors.Is(err, ops.ErrInvalidUnrequestedArrival) ||
			!strings.Contains(err.Error(), "the amount must be a positive exact amount") {
			t.Fatalf("amount %q: %v, want ErrInvalidUnrequestedArrival", amount, err)
		}
	}
	for _, review := range []string{"", "0123456789ABCDEF", "0123456789abcde", "0123456789abcdef0"} {
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			_, _, err := ops.ResolveArrival(t.Context(), runtime, ops.ResolveArrivalRequest{IncidentID: open,
				Outcome: ops.ArrivalDismiss, ExpectedAmount: "9", Review: review, Operator: "operator:alice",
				Reason: "dust"})
			if !errors.Is(err, ops.ErrInvalidUnrequestedArrival) ||
				!strings.Contains(err.Error(), "the review must be the 16 hex characters the incident query prints") {
				t.Fatalf("review %q: %v, want ErrInvalidUnrequestedArrival", review, err)
			}
		})
	}
}

// Two operators accept at once: the second waits for the first and finds its decision; a worker run meanwhile posts
// nothing, and the next one posts once.
func TestRacingAcceptsCreditOnce(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 40_000_000)}, nil))
	incident := f.incident(t, f.depositC, f.token, "open")
	request := ops.ResolveArrivalRequest{IncidentID: incident, Outcome: ops.ArrivalAccept, ExpectedAmount: "40",
		Review: arrivalReview(t, f.db, incident), Operator: "operator:alice", Reason: "first"}

	held := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { held.Rollback() })
	if _, decided, err := ops.ResolveArrival(t.Context(), held, request); err != nil || !decided {
		t.Fatalf("first accept: decided %t, %v", decided, err)
	}
	door, second := runtimeConnection(t, f.db), make(chan error, 1)
	go func() {
		request.Operator, request.Reason = "operator:bob", "second"
		_, decided, err := ops.ResolveArrival(context.Background(), door, request)
		if err == nil && decided {
			err = errors.New("the second accept decided too")
		}
		second <- err
	}()
	waitForBlockedSession(t, f.db)
	f.drain(t, f.block(t, 100))
	if got := f.tokenPostings(t); len(got) != 0 {
		t.Fatalf("the worker posted %q before the accept committed", got)
	}
	if err := held.Commit().Error; err != nil {
		t.Fatalf("commit the first accept: %v", err)
	}
	select {
	case err := <-second:
		if err != nil {
			t.Fatalf("second accept: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the second accept never returned")
	}
	f.drain(t, f.block(t, 100))
	if got, want := f.tokenPostings(t), []string{"40 credit"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("token postings = %q, want %q", got, want)
	}
	if decided := f.scalar(t, `SELECT decided_by FROM unrequested_arrival_incidents WHERE id = ?`, incident); decided != "operator:alice" {
		t.Fatalf("decided by %s, want the first operator", decided)
	}
}

// Two replicas' workers after an accept: one holds the payment's late claim, the other passes it by; it posts once.
func TestTwoWorkersPostAnAcceptedArrivalOnce(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 40_000_000)}, nil))
	if _, _, err := f.resolve(t, f.incident(t, f.depositC, f.token, "open"), ops.ArrivalAccept); err != nil {
		t.Fatal(err)
	}
	held := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { held.Rollback() })
	first, err := NewProcessor(held, "replica-one")
	if err != nil {
		t.Fatal(err)
	}
	if err := first.ProcessNext(t.Context(), f.blockchainID, chainevm.Stream); err != nil {
		t.Fatalf("the first replica's late claim: %v", err)
	}
	second, err := NewProcessor(runtimeConnection(t, f.db), "replica-two")
	if err != nil {
		t.Fatal(err)
	}
	if err := second.ProcessNext(t.Context(), f.blockchainID, chainevm.Stream); !errors.Is(err, ErrNoTransaction) {
		t.Fatalf("the second replica: %v, want ErrNoTransaction while the first holds the payment", err)
	}
	if err := held.Commit().Error; err != nil {
		t.Fatal(err)
	}
	f.drain(t, f.block(t, 100))
	if got, want := f.tokenPostings(t), []string{"40 credit"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("token postings = %q, want %q", got, want)
	}
}

// The worker confirms a second payment while the door accepts the 40 the operator saw: the door waits for it and
// refuses, naming 42, and writes nothing; accepting the 42 then credits both, once.
func TestAnAcceptWaitingOnAConfirmationIsRefusedUntilTheOperatorSeesIt(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 40_000_000)}, nil))
	incident := f.incident(t, f.depositC, f.token, "open")
	second := f.payAt(t, 101, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 2_000_000)}, nil)
	writeAsScanner(t, f.db, f.blockchainID, second, f.addressMode())
	testutil.MoveCheckpoint(t, f.db, f.blockchainID, chainevm.Stream, 101)

	// The confirmation, held open: it holds the second payment and counts it into the incident.
	held := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { held.Rollback() })
	processor, err := NewProcessor(held, "confirmation-race")
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(t.Context(), f.blockchainID, chainevm.Stream); err != nil {
		t.Fatalf("confirm the second payment: %v", err)
	}
	door, accepted, review := runtimeConnection(t, f.db), make(chan error, 1), arrivalReview(t, f.db, incident)
	go func() {
		_, _, err := ops.ResolveArrival(context.Background(), door, ops.ResolveArrivalRequest{IncidentID: incident,
			Outcome: ops.ArrivalAccept, ExpectedAmount: "40", Review: review, Operator: "operator:alice",
			Reason: "the first payment"})
		accepted <- err
	}()
	waitForBlockedSession(t, f.db)
	if err := held.Commit().Error; err != nil {
		t.Fatalf("commit the confirmation: %v", err)
	}
	select {
	case err := <-accepted:
		requireArrivalRefusal(t, err, ops.ArrivalChanged)
		if !strings.Contains(err.Error(), "42 is undecided at the address now, not 40") {
			t.Fatalf("the refusal %q does not name the 42", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the accept never returned")
	}
	f.drain(t, f.block(t, 101))
	if got := f.tokenPostings(t); len(got) != 0 {
		t.Fatalf("a refused accept posted %q", got)
	}
	if written := f.scalar(t, `
		SELECT (SELECT count(*) FROM deposit_wallet_requested_assets WHERE deposit_wallet_id = ? AND chain_asset_id = ?)
		     + (SELECT count(*) FROM audit_events WHERE target_id = ?)`, f.depositC, f.token, incident.String()); written != "0" {
		t.Fatalf("a refused accept wrote %s requested assets and audit rows", written)
	}
	if got, want, series := f.arrivals(t), []string{"customer-c3 token 42 open"}, f.series(t); !reflect.DeepEqual(got, want) || series != "1" {
		t.Fatalf("after the refusal, incidents = %q (series %q), want %q (series 1)", got, series, want)
	}

	if _, decided, err := f.resolveSeen(t, incident, ops.ArrivalAccept, "42"); err != nil || !decided {
		t.Fatalf("accept the 42: decided %t, %v", decided, err)
	}
	f.drain(t, f.block(t, 101))
	if got, want := f.tokenPostings(t), []string{"2 credit", "40 credit"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("token postings = %q, want %q", got, want)
	}
	if got, want := f.arrivals(t), []string{"customer-c3 token 42 accepted"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}
}

// The operator saw dust; a stranger's 500 confirmed before the command ran. The dismissal is refused, naming
// 500.000001, and writes nothing; the money stays open until a dismissal of what is there now covers it.
func TestADismissalOfMoneyThatArrivedAfterTheOperatorLookedIsRefused(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 1)}, nil))
	incident := f.incident(t, f.depositC, f.token, "open")
	f.confirmPayment(t, f.payAt(t, 101, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 500_000_000)}, nil))

	_, decided, err := f.resolveSeen(t, incident, ops.ArrivalDismiss, "0.000001")
	requireArrivalRefusal(t, err, ops.ArrivalChanged)
	if decided || !strings.Contains(err.Error(), "500.000001 is undecided at the address now, not 0.000001") {
		t.Fatalf("the refusal %q (decided %t) does not name the 500.000001", err, decided)
	}
	f.raise(t)
	if got, want, series := f.arrivals(t), []string{"customer-c3 token 500.000001 open"}, f.series(t); !reflect.DeepEqual(got, want) || series != "1" {
		t.Fatalf("after the refusal, incidents = %q (series %q), want %q (series 1)", got, series, want)
	}
	if written := f.scalar(t, `SELECT (SELECT count(*) FROM unrequested_arrival_dismissals)
	                                 + (SELECT count(*) FROM audit_events WHERE target_id = ?)`, incident.String()); written != "0" {
		t.Fatalf("a refused dismissal wrote %s dismissals and audit rows", written)
	}

	dismissed, decided, err := f.resolveSeen(t, incident, ops.ArrivalDismiss, "500.000001")
	if err != nil || !decided || dismissed.Amount != "500.000001" {
		t.Fatalf("dismissing the 500.000001 = %+v, decided %t, %v", dismissed, decided, err)
	}
	if audited := f.scalar(t, `SELECT metadata ->> 'expected_amount' FROM audit_events WHERE id = ?`,
		dismissed.AuditEventID); audited != "500.000001" {
		t.Fatalf("the dismissal's audit records expected amount %q, want 500.000001", audited)
	}
	if got, want, series := f.arrivals(t), []string{"customer-c3 token 500.000001 dismissed"}, f.series(t); !reflect.DeepEqual(got, want) || series != "" {
		t.Fatalf("after the dismissal, incidents = %q (series %q), want %q and none open", got, series, want)
	}
}

// The command starts while the incident reads the dust and a confirmation of a 500 holds the wallet's lock: the door
// waits for it, then refuses, naming 500.000001, and covers nothing.
func TestADismissalWaitingOnAConfirmationIsRefused(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 1)}, nil))
	incident := f.incident(t, f.depositC, f.token, "open")
	real := f.payAt(t, 101, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 500_000_000)}, nil)
	writeAsScanner(t, f.db, f.blockchainID, real, f.addressMode())
	testutil.MoveCheckpoint(t, f.db, f.blockchainID, chainevm.Stream, 101)
	held := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { held.Rollback() })
	processor, err := NewProcessor(held, "confirmation-before-the-dismissal")
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(t.Context(), f.blockchainID, chainevm.Stream); err != nil {
		t.Fatalf("confirm the 500: %v", err)
	}
	if got, want := f.arrivals(t), []string{"customer-c3 token 0.000001 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("premise: the operator reads %q, want %q", got, want)
	}
	door, dismissed, review := runtimeConnection(t, f.db), make(chan error, 1), arrivalReview(t, f.db, incident)
	go func() {
		_, _, err := ops.ResolveArrival(context.Background(), door, ops.ResolveArrivalRequest{IncidentID: incident,
			Outcome: ops.ArrivalDismiss, ExpectedAmount: "0.000001", Review: review, Operator: "operator:alice",
			Reason: "address poisoning dust"})
		dismissed <- err
	}()
	waitForBlockedSession(t, f.db)
	if err := held.Commit().Error; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-dismissed:
		requireArrivalRefusal(t, err, ops.ArrivalChanged)
		if !strings.Contains(err.Error(), "500.000001 is undecided at the address now, not 0.000001") {
			t.Fatalf("the refusal %q does not name the 500.000001", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the dismissal never returned")
	}
	if covered := f.scalar(t, `SELECT count(*)::text FROM unrequested_arrival_dismissals`); covered != "0" {
		t.Fatalf("a refused dismissal covered %s effects", covered)
	}
	if got, want, series := f.arrivals(t), []string{"customer-c3 token 500.000001 open"}, f.series(t); !reflect.DeepEqual(got, want) || series != "1" {
		t.Fatalf("after the refusal, incidents = %q (series %q), want %q (series 1)", got, series, want)
	}
}

// A payment the scanner is writing when the door starts named no wallet: the door waits for the write, leaves the
// payment still confirming undecided, and its confirmation opens a new incident that a second accept credits. Nothing
// is left uncounted.
func TestAPaymentWrittenWhileTheDoorAcceptsIsRaisedAgain(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	// Dust dismissed first: the acceptance credits it too, so it no longer offsets what arrives after.
	f.confirmPayment(t, f.payAt(t, 99, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 5_000_000)}, nil))
	if _, _, err := f.resolve(t, f.incident(t, f.depositC, f.token, "open"), ops.ArrivalDismiss); err != nil {
		t.Fatal(err)
	}
	f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 40_000_000)}, nil))
	incident := f.incident(t, f.depositC, f.token, "open")
	late := f.payAt(t, 101, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 2_000_000)}, nil)

	// The scanner's write, held open: it resolved no wallet for the token before the accept.
	held := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { held.Rollback() })
	writer, err := canonical.NewWriter(held, f.addressMode())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.WriteTx(t.Context(), held, canonical.Batch{
		BlockchainID: f.blockchainID, AllowlistRevision: 1, Source: models.ChainEventSourceNode,
		Provider: "unrequested:test", Status: models.ChainEventStatusCanonical,
		Finality: models.ChainFinalityProvisional, ObservedAt: time.Now().UTC().Truncate(time.Microsecond),
		ObservationMeta: []byte(`{"rpc":"unrequested"}`), Transactions: []canonical.Transaction{late},
	}); err != nil {
		t.Fatalf("write the late payment: %v", err)
	}
	door, accepted, review := runtimeConnection(t, f.db), make(chan error, 1), arrivalReview(t, f.db, incident)
	go func() {
		_, decided, err := ops.ResolveArrival(context.Background(), door, ops.ResolveArrivalRequest{IncidentID: incident,
			Outcome: ops.ArrivalAccept, ExpectedAmount: "40", Review: review, Operator: "operator:alice",
			Reason: "the token for an ether invoice"})
		if err == nil && !decided {
			err = errors.New("the accept decided nothing")
		}
		accepted <- err
	}()
	waitForBlockedSession(t, f.db)
	if err := held.Commit().Error; err != nil {
		t.Fatalf("commit the late payment: %v", err)
	}
	waitFor(t, "the accept", accepted)
	f.drain(t, late.Block)
	if got, want := f.arrivals(t), []string{
		"customer-c3 token 2 open", "customer-c3 token 45 accepted", "customer-c3 token 5 dismissed",
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}
	if _, decided, err := f.resolve(t, f.incident(t, f.depositC, f.token, "open"), ops.ArrivalAccept); err != nil || !decided {
		t.Fatalf("second accept: decided %t, %v", decided, err)
	}
	f.drain(t, late.Block)
	if got, want := f.tokenPostings(t), []string{"2 credit", "5 credit", "40 credit"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("token postings = %q, want %q", got, want)
	}
}

// A confirmation that counts while the door decides waits for it, then counts what the door left: the payment it
// confirms, not the money the door just covered. (An accept holds the asset's writes at the address too: a payment
// written meanwhile names the wallet, TestAPaymentWrittenWhileAnAcceptRequestsTheAssetNamesTheWallet.)
func TestAConfirmationWaitingOnTheDoorCountsWhatTheDoorLeft(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 40_000_000)}, nil))
	incident := f.incident(t, f.depositC, f.token, "open")

	// The dismissal, held open: it holds the wallet's lock and the incident.
	held := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { held.Rollback() })
	if _, decided, err := ops.ResolveArrival(t.Context(), held, ops.ResolveArrivalRequest{IncidentID: incident,
		Outcome: ops.ArrivalDismiss, ExpectedAmount: "40", Review: arrivalReview(t, f.db, incident),
		Operator: "operator:alice", Reason: "first payment"}); err != nil || !decided {
		t.Fatalf("dismiss: decided %t, %v", decided, err)
	}
	next := f.payAt(t, 101, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 2_000_000)}, nil)
	writeAsScanner(t, f.db, f.blockchainID, next, f.addressMode())
	testutil.MoveCheckpoint(t, f.db, f.blockchainID, chainevm.Stream, 101)
	worker, drained := runtimeConnection(t, f.db), make(chan error, 1)
	go func() {
		processor, err := NewProcessor(worker, "counts-after-the-door")
		if err == nil {
			_, err = Drain(context.Background(), processor, f.blockchainID, chainevm.Stream, 10)
		}
		drained <- err
	}()
	waitForBlockedSession(t, f.db)
	if err := held.Commit().Error; err != nil {
		t.Fatalf("commit the dismissal: %v", err)
	}
	select {
	case err := <-drained:
		if err != nil {
			t.Fatalf("drain: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the confirmation never returned")
	}
	if got, want := f.arrivals(t), []string{"customer-c3 token 2 open", "customer-c3 token 40 dismissed"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}
}

// A decided incident is evidence: not even the runtime role rewrites it.
func TestADecidedIncidentIsNeverRewritten(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	f.confirmPayment(t, f.transferAt(t, 100, f.stranger, f.customerD, "1000000000000000000"))
	incident := f.incident(t, f.depositD, f.native, "open")
	if _, _, err := f.resolve(t, incident, ops.ArrivalDismiss); err != nil {
		t.Fatal(err)
	}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err := runtime.Exec(`UPDATE unrequested_arrival_incidents SET status = 'open', closed_at = NULL,
		                       decided_by = NULL, decision_reason = NULL, audit_event_id = NULL WHERE id = ?`, incident).Error
		testutil.RequireRefusal(t, err, "55000", "is already dismissed", "reopen a dismissed incident")
	})
}

// The door holds the payments before the wallet's lock, so a worker confirming one of them while the door waits
// passes it by. One still confirming was not decided: once it confirms it is raised again, not credited.
func TestAWorkerPassesByAPaymentTheDoorHolds(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 40_000_000)}, nil))
	incident := f.incident(t, f.depositC, f.token, "open")
	pending := f.payAt(t, 101, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 2_000_000)}, nil)
	writeAsScanner(t, f.db, f.blockchainID, pending, f.addressMode())
	testutil.MoveCheckpoint(t, f.db, f.blockchainID, chainevm.Stream, 101)

	// The incident row, held: the door gets as far as it, holding the payments and the wallet's lock.
	blocker := f.db.Begin()
	t.Cleanup(func() { blocker.Rollback() })
	if err := blocker.Exec(`SELECT 1 FROM unrequested_arrival_incidents WHERE id = ? FOR UPDATE`, incident).Error; err != nil {
		t.Fatal(err)
	}
	door, accepted, review := runtimeConnection(t, f.db), make(chan error, 1), arrivalReview(t, f.db, incident)
	go func() {
		_, _, err := ops.ResolveArrival(context.Background(), door, ops.ResolveArrivalRequest{IncidentID: incident,
			Outcome: ops.ArrivalAccept, ExpectedAmount: "40", Review: review, Operator: "operator:alice",
			Reason: "the first payment"})
		accepted <- err
	}()
	waitForBlockedSession(t, f.db)
	worker, drained := runtimeConnection(t, f.db), make(chan error, 1)
	go func() {
		processor, err := NewProcessor(worker, "passes-by")
		if err == nil {
			_, err = Drain(context.Background(), processor, f.blockchainID, chainevm.Stream, 10)
		}
		drained <- err
	}()
	select {
	case err := <-drained:
		if err != nil {
			t.Fatalf("drain beside the door: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the worker took a payment the door holds and waited on the door")
	}
	if err := blocker.Commit().Error; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-accepted:
		if err != nil {
			t.Fatalf("accept: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the accept never returned")
	}
	f.drain(t, pending.Block)
	if got, want := f.tokenPostings(t), []string{"40 credit"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("token postings = %q, want %q", got, want)
	}
	if got, want := f.arrivals(t), []string{"customer-c3 token 2 open", "customer-c3 token 40 accepted"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}
}

// On Ethereum and BSC: accepting a stranger's ether at token-only D credits it alone, not our top-up or the leftover
// D swept back, nor its fee.
func TestAcceptingUnrequestedEtherLeavesOurOwnTransfersOut(t *testing.T) {
	t.Parallel()
	for _, network := range evmNetworks {
		t.Run(network.name, func(t *testing.T) {
			f := seedUnrequestedOn(t, network.reference)
			topUp := f.confirmPayment(t, f.transferAt(t, 100, f.treasury, f.customerD, "300000000000000"))
			leftover := f.confirmPayment(t, f.transferAt(t, 101, f.customerD, f.treasury, "100000000000000"))
			paid := f.confirmPayment(t, f.transferAt(t, 102, f.stranger, f.customerD, "20000000000000000"))
			store, err := repositories.NewSQLExternalAPIStore(f.db, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			listed := func() []uuid.UUID {
				t.Helper()
				var ids []uuid.UUID
				for _, query := range []repositories.TransactionListQuery{{WalletID: &f.depositD, Limit: 50},
					{Type: "payment", Limit: 50}} {
					records, err := store.ListTransactions(t.Context(), query)
					if err != nil {
						t.Fatal(err)
					}
					for _, record := range records {
						ids = append(ids, record.ID)
					}
				}
				return ids
			}
			if before := listed(); len(before) != 0 {
				t.Fatalf("premise: nothing listed for D before the accept, got %v", before)
			}

			accepted, decided, err := f.resolve(t, f.incident(t, f.depositD, f.native, "open"), ops.ArrivalAccept)
			if err != nil || !decided || accepted.Amount != "0.02" || accepted.Transactions != 1 {
				t.Fatalf("accept = %+v, decided %t, %v; want 0.02 in one transaction", accepted, decided, err)
			}
			f.drain(t, f.block(t, 102))
			if credited := f.scalar(t, `SELECT COALESCE(trim_scale(sum(amount)), 0)::text FROM ledger_postings
			                             WHERE chain_asset_id = ? AND direction = 'credit'`, f.native); credited != "0.02" {
				t.Fatalf("ether credited %s for a 0.02 arrival", credited)
			}
			if got := listed(); !reflect.DeepEqual(got, []uuid.UUID{paid, paid}) {
				t.Fatalf("D's transactions and the deposits = %v, want only the stranger's %s (top-up %s, leftover %s)",
					got, paid, topUp, leftover)
			}
			if balance := f.scalar(t, `
				SELECT COALESCE(trim_scale(sum(effect.amount)), 0)::text
				  FROM chain_effects AS effect JOIN deposit_wallets AS deposit ON deposit.wallet_id = effect.wallet_id
				 WHERE deposit.id = ? AND effect.chain_asset_id = ?`, f.depositD, f.native); balance != "0.02" {
				t.Fatalf("D's ether as the ledger attributes it = %s, want 0.02", balance)
			}
		})
	}
}
