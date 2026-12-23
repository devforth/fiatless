package confirmationworker

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const paymentReason = "an airdrop to every customer"

// What the payment review prints for the payment, read as the runtime role.
func (f unrequestedFixture) reviewPayment(t *testing.T, transaction uuid.UUID) []ops.PaymentArrivals {
	t.Helper()
	var reviewed ops.PaymentReview
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		var err error
		if reviewed, err = ops.ReviewPaymentArrivals(t.Context(), runtime, transaction); err != nil {
			t.Fatalf("review the payment: %v", err)
		}
	})
	if reviewed.TransactionID != transaction {
		t.Fatalf("the review names transaction %s, want %s", reviewed.TransactionID, transaction)
	}
	return reviewed.Arrivals
}

// The payment door as the runtime role, for an operator who saw seen.
func (f unrequestedFixture) decidePayment(
	t *testing.T, seen ops.PaymentArrivals, outcome string, console uuid.UUID,
) (resolved ops.ResolvedPaymentArrivals, decided bool, err error) {
	t.Helper()
	return f.decidePaymentWithin(t, seen, outcome, console, 0)
}

// As decidePayment, with the console's accept bound lowered to limit.
func (f unrequestedFixture) decidePaymentWithin(
	t *testing.T, seen ops.PaymentArrivals, outcome string, console uuid.UUID, limit int,
) (resolved ops.ResolvedPaymentArrivals, decided bool, err error) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		resolved, decided, err = ops.ResolvePaymentArrivals(t.Context(), runtime, ops.ResolvePaymentArrivalsRequest{
			TransactionID: seen.TransactionID, ChainAssetID: seen.ChainAssetID, Outcome: outcome,
			ExpectedIncidents: seen.Incidents, ExpectedAmount: seen.Amount, Review: seen.Review,
			Operator: "operator:alice", Reason: paymentReason, ConsoleAuditEventID: console,
			ConsoleAcceptLimit: limit,
		})
	})
	return resolved, decided, err
}

// What the door left behind of the second token: requested rows, named effects, dismissals and audit rows.
func (f unrequestedFixture) secondTrail(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `
		SELECT (SELECT count(*) FROM deposit_wallet_requested_assets WHERE chain_asset_id = ?) || ' requested, ' ||
		       (SELECT count(*) FROM chain_effects WHERE chain_asset_id = ? AND wallet_id IS NOT NULL) || ' named, ' ||
		       (SELECT count(*) FROM unrequested_arrival_dismissals) || ' dismissed, ' ||
		       (SELECT count(*) FROM audit_events WHERE action LIKE 'unrequested_arrival.%') || ' audited'`,
		f.second, f.second)
}

// One payment of a token no customer asked for, to four of them: four incidents, which one call accepts. The base
// decided them one ResolveArrival each.
func TestOnePaymentToManyCustomersIsAcceptedInOneCall(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	mustExec(t, f.db, `UPDATE deposit_wallets SET history_sync_status = 'completed', history_sync_completed_at = now()
	                    WHERE id IN (?, ?)`, f.depositA, f.depositB)
	paid := f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(1, f.secondContract, f.stranger, f.customerA, 1_000_000),
		erc20TransferLog(2, f.secondContract, f.stranger, f.customerB, 2_000_000),
		erc20TransferLog(3, f.secondContract, f.stranger, f.customerC, 3_000_000),
		erc20TransferLog(4, f.secondContract, f.stranger, f.customerD, 4_000_000),
	}, nil))
	open := []string{"customer-a1 second 1 open", "customer-b2 second 2 open", "customer-c3 second 3 open",
		"customer-d4 second 4 open"}
	if got := f.arrivals(t); !reflect.DeepEqual(got, open) {
		t.Fatalf("incidents = %q, want %q", got, open)
	}
	// Its confirmation stored the verdict the arrivals are counted by, read by key from then on.
	if stored := f.scalar(t, `SELECT string_agg(sent_by_own_wallet::text, ',') FROM own_spend_verdicts
	                           WHERE chain_transaction_id = ? AND chain_asset_id = ?`, paid, f.second); stored != "false" {
		t.Fatalf("the payment's stored own-spend verdicts = %q, want one false", stored)
	}

	// The runbook's query finds the payment behind them.
	runbook, err := os.ReadFile("../../../frontend/docs-site/operate/alerts/deposits.md")
	if err != nil {
		t.Fatal(err)
	}
	query, _, _ := strings.Cut(string(runbook)[strings.Index(string(runbook),
		"-- The payments behind the open incidents"):], "```")
	var behind []struct {
		TransactionID uuid.UUID `gorm:"column:chain_transaction_id"`
		AssetID       uuid.UUID `gorm:"column:chain_asset_id"`
		Incidents     int       `gorm:"column:incidents"`
	}
	if err := f.db.Raw(query).Scan(&behind).Error; err != nil || len(behind) != 1 || behind[0].TransactionID != paid ||
		behind[0].AssetID != f.second || behind[0].Incidents != 4 {
		t.Fatalf("the runbook's query found %+v (%v), want the payment with 4 incidents", behind, err)
	}

	seen := f.reviewPayment(t, paid)
	if len(seen) != 1 || seen[0].ChainAssetID != f.second || seen[0].Incidents != 4 || seen[0].Amount != "10" ||
		seen[0].Shared != 0 || seen[0].SharedAmount != "0" || seen[0].Symbol != "ETH" {
		t.Fatalf("the review = %+v, want 4 incidents holding 10 of the second token, its coin's ETH, none shared", seen)
	}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		resolved, decided, err := ops.ResolvePaymentArrivals(t.Context(), runtime, ops.ResolvePaymentArrivalsRequest{
			TransactionID: paid, ChainAssetID: f.second, Outcome: ops.ArrivalAccept, ExpectedIncidents: 4,
			ExpectedAmount: "10", Review: seen[0].Review, Operator: "operator:alice", Reason: paymentReason})
		if err != nil || !decided || resolved.Status != "accepted" || resolved.Incidents != 4 {
			t.Fatalf("accept = %+v, decided %t, %v", resolved, decided, err)
		}
	})
	if got, want := f.arrivals(t), []string{"customer-a1 second 1 accepted", "customer-b2 second 2 accepted",
		"customer-c3 second 3 accepted", "customer-d4 second 4 accepted"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}
	// One audit row, naming the payment, behind every incident.
	decision := f.scalar(t, `
		SELECT count(DISTINCT incident.audit_event_id) || ' ' || min(audit.action) || ' ' || min(audit.target_id) || ' ' ||
		       min(incident.decided_by) || ' ' || (min(audit.metadata ->> 'incidents')) || ' ' ||
		       min(audit.metadata ->> 'review')
		  FROM unrequested_arrival_incidents AS incident JOIN audit_events AS audit ON audit.id = incident.audit_event_id`)
	if decision != "1 unrequested_arrival.payment_accepted "+paid.String()+" operator:alice 4 "+seen[0].Review {
		t.Fatalf("the decision records %q", decision)
	}
	if trail := f.secondTrail(t); trail != "4 requested, 4 named, 0 dismissed, 1 audited" {
		t.Fatalf("the accept left %s", trail)
	}

	// The worker posts each customer's credit once, and the merchant hears of all four in one event.
	f.drain(t, f.block(t, 100))
	f.drain(t, f.block(t, 100))
	credits := f.scalar(t, `
		SELECT string_agg(trim_scale(amount)::text || ' ' || direction, ', ' ORDER BY amount)
		  FROM ledger_postings WHERE chain_asset_id = ? AND source_type = 'chain_effect'`, f.second)
	if credits != "1 credit, 2 credit, 3 credit, 4 credit" {
		t.Fatalf("second token postings = %s", credits)
	}
	confirmed := transactionEvents(t, lateLinkFixture{db: f.db, transactionID: paid}, "transaction.confirmed")
	if len(confirmed) != 1 || len(confirmed[0].Credits) != 4 {
		t.Fatalf("transaction.confirmed = %+v, want one naming the four customers", confirmed)
	}

	again, decided, err := f.decidePayment(t, seen[0], ops.ArrivalAccept, uuid.Nil)
	if err != nil || decided || again.Status != "accepted" || again.Incidents != 4 || again.Amount != "10" ||
		again.DecidedBy != "operator:alice" {
		t.Fatalf("a second accept = %+v, decided %t, %v; want the first decision", again, decided, err)
	}
	if trail := f.secondTrail(t); trail != "4 requested, 4 named, 0 dismissed, 1 audited" {
		t.Fatalf("the repeat wrote: %s", trail)
	}
}

// The door decides exactly the arrivals reviewed, another payment's at the same addresses included, or nothing.
func TestThePaymentDoorDecidesExactlyWhatWasReviewed(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	first := f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(1, f.secondContract, f.stranger, f.customerC, 3_000_000),
		erc20TransferLog(2, f.secondContract, f.stranger, f.customerD, 4_000_000),
	}, nil))
	other := f.confirmPayment(t, f.payAt(t, 101, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(1, f.secondContract, f.stranger, f.customerC, 5_000_000)}, nil))
	seen := f.reviewPayment(t, first)
	if len(seen) != 1 || seen[0].Incidents != 2 || seen[0].Amount != "12" || seen[0].Shared != 1 ||
		seen[0].SharedAmount != "5" {
		t.Fatalf("the review = %+v, want 2 incidents holding 12, one of them 5 of another payment", seen)
	}

	// More arrives at D after the review: refused, naming what is undecided now, and nothing changes.
	f.confirmPayment(t, f.payAt(t, 102, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(1, f.secondContract, f.stranger, f.customerD, 7_000_000)}, nil))
	_, decided, err := f.decidePayment(t, seen[0], ops.ArrivalDismiss, uuid.Nil)
	requireArrivalRefusal(t, err, ops.ArrivalChanged)
	if decided || !strings.Contains(err.Error(), "2 incidents hold 19 ") {
		t.Fatalf("the stale decision = decided %t, %v; want it refused with what is undecided now", decided, err)
	}
	if got, want := f.arrivals(t), []string{"customer-c3 second 8 open", "customer-d4 second 11 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after the refusal, incidents = %q, want %q", got, want)
	}
	if trail := f.secondTrail(t); trail != "0 requested, 0 named, 0 dismissed, 0 audited" {
		t.Fatalf("the refusal wrote: %s", trail)
	}

	// Our own transfer there is no arrival, in the review as in the incidents.
	f.confirmPayment(t, f.payAt(t, 103, f.treasury, []chainevm.LogObservation{
		erc20TransferLog(1, f.secondContract, f.treasury, f.customerC, 9_000_000)}, nil))
	seen = f.reviewPayment(t, first)
	if seen[0].Amount != "19" || seen[0].Shared != 2 || seen[0].SharedAmount != "12" {
		t.Fatalf("the second review = %+v, want 19 undecided, 12 of it two other payments'", seen[0])
	}
	dismissed, decided, err := f.decidePayment(t, seen[0], ops.ArrivalDismiss, uuid.Nil)
	if err != nil || !decided || dismissed.Status != "dismissed" || dismissed.Incidents != 2 || dismissed.Amount != "19" {
		t.Fatalf("dismiss = %+v, decided %t, %v", dismissed, decided, err)
	}
	if got, want := f.arrivals(t), []string{"customer-c3 second 8 dismissed", "customer-d4 second 11 dismissed"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}
	if trail := f.secondTrail(t); trail != "0 requested, 0 named, 4 dismissed, 1 audited" {
		t.Fatalf("the dismissal left %s", trail)
	}

	// The other payment's arrival went with it; nothing of either is open now.
	if left := f.reviewPayment(t, other); len(left) != 0 {
		t.Fatalf("the other payment still shows %+v", left)
	}
	_, _, err = f.decidePayment(t, ops.PaymentArrivals{TransactionID: other, ChainAssetID: f.second, Incidents: 1,
		Amount: "5", Review: seen[0].Review}, ops.ArrivalDismiss, uuid.Nil)
	requireArrivalRefusal(t, err, ops.ArrivalNotOpen)
	if again, decided, err := f.decidePayment(t, seen[0], ops.ArrivalDismiss, uuid.Nil); err != nil || decided ||
		again.AuditEventID != dismissed.AuditEventID || again.Amount != "19" {
		t.Fatalf("a second dismissal = %+v, decided %t, %v; want the first", again, decided, err)
	}
	_, _, err = f.decidePayment(t, seen[0], ops.ArrivalAccept, uuid.Nil)
	requireArrivalRefusal(t, err, ops.ArrivalNotOpen)
	if !strings.Contains(err.Error(), "already dismissed") {
		t.Fatalf("an accept after the dismissal = %v, want it named", err)
	}
	f.drain(t, f.block(t, 103))
	if postings := f.scalar(t, `SELECT count(*)::text FROM ledger_postings
	                             WHERE chain_asset_id = ? AND source_type = 'chain_effect' AND direction = 'credit'`,
		f.second); postings != "0" {
		t.Fatalf("a dismissed payment posted %s credits", postings)
	}
}

// Each figure of the review binds the decision: any one other than the review's refuses it, deciding nothing.
func TestEachFigureOfTheReviewBindsThePaymentDoor(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	paid := f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(1, f.secondContract, f.stranger, f.customerC, 3_000_000),
		erc20TransferLog(2, f.secondContract, f.stranger, f.customerD, 4_000_000)}, nil))
	seen := f.reviewPayment(t, paid)[0]
	for name, edit := range map[string]func(*ops.PaymentArrivals){
		"the count":  func(p *ops.PaymentArrivals) { p.Incidents = 3 },
		"the amount": func(p *ops.PaymentArrivals) { p.Amount = "7.5" },
		"the review": func(p *ops.PaymentArrivals) { p.Review = "0123456789abcdef" },
	} {
		request := seen
		edit(&request)
		for _, outcome := range []string{ops.ArrivalAccept, ops.ArrivalDismiss} {
			if _, _, err := f.decidePayment(t, request, outcome, uuid.Nil); err == nil ||
				!strings.HasPrefix(err.Error(), ops.ArrivalChanged+":") {
				t.Errorf("%s %s other than the review's = %v, want arrival_changed", outcome, name, err)
			}
		}
	}
	if trail := f.secondTrail(t); trail != "0 requested, 0 named, 0 dismissed, 0 audited" {
		t.Fatalf("the refusals wrote: %s", trail)
	}
}

// An address whose arrival of the payment was decided alone is no longer the payment's to decide; one decided with a
// later payment counts the dismissed arrival as ResolveArrival does.
func TestAnArrivalDecidedAloneLeavesThePayment(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	first := f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(1, f.secondContract, f.stranger, f.customerC, 3_000_000),
		erc20TransferLog(2, f.secondContract, f.stranger, f.customerD, 4_000_000)}, nil))
	if _, _, err := f.resolve(t, f.incident(t, f.depositC, f.second, "open"), ops.ArrivalDismiss); err != nil {
		t.Fatal(err)
	}
	second := f.confirmPayment(t, f.payAt(t, 101, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(1, f.secondContract, f.stranger, f.customerC, 5_000_000)}, nil))
	seen := f.reviewPayment(t, first)
	if len(seen) != 1 || seen[0].Incidents != 1 || seen[0].Amount != "4" || seen[0].Shared != 0 {
		t.Fatalf("the review = %+v, want D's 4 alone", seen)
	}
	if _, decided, err := f.decidePayment(t, seen[0], ops.ArrivalDismiss, uuid.Nil); err != nil || !decided {
		t.Fatalf("dismiss: decided %t, %v", decided, err)
	}
	third := f.confirmPayment(t, f.payAt(t, 102, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(1, f.secondContract, f.stranger, f.customerD, 7_000_000)}, nil))

	// Accepting the second payment at C credits the first's dismissed 3 too; dismissing the third at D covers its 7.
	if accepted, _, err := f.decidePayment(t, f.reviewPayment(t, second)[0], ops.ArrivalAccept, uuid.Nil); err != nil ||
		accepted.Amount != "8" {
		t.Fatalf("accept = %+v, %v; want 8", accepted, err)
	}
	if _, decided, err := f.decidePayment(t, f.reviewPayment(t, third)[0], ops.ArrivalDismiss, uuid.Nil); err != nil ||
		!decided {
		t.Fatalf("dismiss the third: decided %t, %v", decided, err)
	}
	want := []string{"customer-c3 second 3 dismissed", "customer-c3 second 8 accepted", "customer-d4 second 4 dismissed",
		"customer-d4 second 7 dismissed"}
	if got := f.arrivals(t); !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}
}

// As waitForBlockedSession, for at least n sessions.
func waitForBlockedSessions(t *testing.T, db *gorm.DB, n int64) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var waiting int64
		if err := db.Raw(`
			SELECT count(*) FROM pg_locks AS lock JOIN pg_stat_activity AS session ON session.pid = lock.pid
			 WHERE NOT lock.granted AND session.datname = current_database()`).Row().Scan(&waiting); err != nil {
			t.Fatalf("read pg_locks: %v", err)
		}
		if waiting >= n {
			return
		}
	}
	t.Fatalf("fewer than %d sessions waited", n)
}

// A payment the scanner writes at an address while the door accepts there waits for it and names the customer's
// wallet, as beside ResolveArrival.
func TestAPaymentWrittenDuringThePaymentDoorNamesItsCustomer(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	first := f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(1, f.secondContract, f.stranger, f.customerC, 3_000_000),
		erc20TransferLog(2, f.secondContract, f.stranger, f.customerD, 4_000_000)}, nil))
	seen := f.reviewPayment(t, first)[0]
	// D's lock held: the door stops there, past its locks on both addresses' writes.
	holder := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { holder.Rollback() })
	if err := depositrecon.LockArrivals(holder, f.depositD); err != nil {
		t.Fatal(err)
	}
	door, decided := runtimeConnection(t, f.db), make(chan error, 1)
	go func() {
		_, _, err := ops.ResolvePaymentArrivals(context.Background(), door, ops.ResolvePaymentArrivalsRequest{
			TransactionID: first, ChainAssetID: f.second, Outcome: ops.ArrivalAccept,
			ExpectedIncidents: seen.Incidents, ExpectedAmount: seen.Amount, Review: seen.Review,
			Operator: "operator:alice", Reason: paymentReason,
		})
		decided <- err
	}()
	waitForBlockedSession(t, f.db)

	writer, err := canonical.NewWriter(runtimeConnection(t, f.db), f.addressMode())
	if err != nil {
		t.Fatal(err)
	}
	second := f.payAt(t, 101, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(1, f.secondContract, f.stranger, f.customerC, 5_000_000)}, nil)
	written := make(chan error, 1)
	go func() {
		_, err := writer.Write(context.Background(), canonical.Batch{
			BlockchainID: f.blockchainID, AllowlistRevision: 1, Source: models.ChainEventSourceNode,
			Provider: "payment-door:test", Status: models.ChainEventStatusCanonical,
			Finality: models.ChainFinalityProvisional, ObservedAt: time.Now().UTC().Truncate(time.Microsecond),
			ObservationMeta: []byte(`{"rpc":"payment-door"}`), Transactions: []canonical.Transaction{second},
		})
		written <- err
	}()
	waitForBlockedSessions(t, f.db, 2)
	if err := holder.Commit().Error; err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the door", decided)
	waitFor(t, "the write", written)
	if named := f.scalar(t, `
		SELECT count(*)::text FROM chain_effects AS effect
		  JOIN chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		  JOIN chain_transactions AS payment ON payment.id = event.chain_transaction_id
		 WHERE payment.tx_hash = ? AND effect.chain_asset_id = ? AND effect.amount > 0
		   AND effect.wallet_id = (SELECT wallet_id FROM deposit_wallets WHERE id = ?)`,
		second.TxHash, f.second, f.depositC); named != "1" {
		t.Fatalf("the payment written during the accept names C's wallet %s times, want once", named)
	}
}

// Two identical decisions at once, as a double click sends them: one decides, the other answers with that decision.
func TestASecondDecisionWhileTheFirstRunsAnswersWithIt(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	paid := f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(1, f.secondContract, f.stranger, f.customerC, 3_000_000),
		erc20TransferLog(2, f.secondContract, f.stranger, f.customerD, 4_000_000)}, nil))
	seen := f.reviewPayment(t, paid)[0]
	holder := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { holder.Rollback() })
	if err := depositrecon.LockArrivals(holder, f.depositD); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		resolved ops.ResolvedPaymentArrivals
		decided  bool
		err      error
	}
	answers := make(chan answer, 2)
	for range 2 {
		door := runtimeConnection(t, f.db)
		go func() {
			resolved, decided, err := ops.ResolvePaymentArrivals(context.Background(), door,
				ops.ResolvePaymentArrivalsRequest{TransactionID: paid, ChainAssetID: f.second, Outcome: ops.ArrivalAccept,
					ExpectedIncidents: seen.Incidents, ExpectedAmount: seen.Amount, Review: seen.Review,
					Operator: "operator:alice", Reason: paymentReason})
			answers <- answer{resolved, decided, err}
		}()
	}
	waitForBlockedSessions(t, f.db, 2)
	if err := holder.Commit().Error; err != nil {
		t.Fatal(err)
	}
	var got []answer
	for range 2 {
		select {
		case one := <-answers:
			got = append(got, one)
		case <-time.After(30 * time.Second):
			t.Fatal("a decision never returned")
		}
	}
	if got[0].err != nil || got[1].err != nil || got[0].decided == got[1].decided ||
		got[0].resolved.AuditEventID != got[1].resolved.AuditEventID || got[0].resolved.Amount != "7" {
		t.Fatalf("two decisions at once = %+v; want one decided and the other answering with it", got)
	}
	if trail := f.secondTrail(t); trail != "2 requested, 2 named, 0 dismissed, 1 audited" {
		t.Fatalf("two decisions at once left %s", trail)
	}
}

// A confirmation at one of the addresses held open: the door waits for it, finds what it added and refuses.
func TestThePaymentDoorWaitsForAConfirmationAtOneOfItsAddresses(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	first := f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(1, f.secondContract, f.stranger, f.customerC, 3_000_000),
		erc20TransferLog(2, f.secondContract, f.stranger, f.customerD, 4_000_000)}, nil))
	seen := f.reviewPayment(t, first)[0]
	writeAsScanner(t, f.db, f.blockchainID, f.payAt(t, 101, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(1, f.secondContract, f.stranger, f.customerC, 5_000_000)}, nil), f.addressMode())
	testutil.MoveCheckpoint(t, f.db, f.blockchainID, chainevm.Stream, 101)
	held := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { held.Rollback() })
	processor, err := NewProcessor(held, "confirmation-before-the-door")
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(t.Context(), f.blockchainID, chainevm.Stream); err != nil {
		t.Fatalf("confirm the second payment: %v", err)
	}
	door, decided := runtimeConnection(t, f.db), make(chan error, 1)
	go func() {
		_, _, err := ops.ResolvePaymentArrivals(context.Background(), door, ops.ResolvePaymentArrivalsRequest{
			TransactionID: first, ChainAssetID: f.second, Outcome: ops.ArrivalAccept,
			ExpectedIncidents: seen.Incidents, ExpectedAmount: seen.Amount, Review: seen.Review,
			Operator: "operator:alice", Reason: paymentReason,
		})
		decided <- err
	}()
	waitForBlockedSession(t, f.db)
	if err := held.Commit().Error; err != nil {
		t.Fatalf("commit the confirmation: %v", err)
	}
	select {
	case err = <-decided:
	case <-time.After(30 * time.Second):
		t.Fatal("the door never returned")
	}
	requireArrivalRefusal(t, err, ops.ArrivalChanged)
	want := []string{"customer-c3 second 8 open", "customer-d4 second 4 open"}
	if got := f.arrivals(t); !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}
	if trail := f.secondTrail(t); trail != "0 requested, 0 named, 0 dismissed, 0 audited" {
		t.Fatalf("the refused door wrote: %s", trail)
	}
}

// What ResolveArrival refuses at one address refuses the whole payment, and the refusal names that customer.
func TestThePaymentDoorRefusesAtOneAddressAndDecidesNothing(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	// A's history is still being walked; B's, C's and D's are completed.
	mustExec(t, f.db, `UPDATE deposit_wallets SET history_sync_status = 'completed', history_sync_completed_at = now()
	                    WHERE id = ?`, f.depositB)
	paid := f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(1, f.secondContract, f.stranger, f.customerA, 1_000_000),
		erc20TransferLog(2, f.secondContract, f.stranger, f.customerB, 2_000_000),
		erc20TransferLog(3, f.secondContract, f.stranger, f.customerC, 3_000_000),
		erc20TransferLog(4, f.secondContract, f.stranger, f.customerD, 4_000_000),
	}, nil))
	seen := f.reviewPayment(t, paid)[0]

	_, _, err := f.decidePayment(t, seen, ops.ArrivalAccept, uuid.Nil)
	requireArrivalRefusal(t, err, ops.ArrivalHistoryIncomplete)
	if !strings.Contains(err.Error(), "1 of the 4 incidents are refused; nothing was decided. Customer customer-a1 first") {
		t.Fatalf("the refusal = %v, want it to name A", err)
	}
	mustExec(t, f.db, `UPDATE chain_assets SET deposit_enabled = false WHERE id = ?`, f.second)
	_, _, err = f.decidePayment(t, seen, ops.ArrivalAccept, uuid.Nil)
	requireArrivalRefusal(t, err, ops.ArrivalNotDepositable)
	if trail := f.secondTrail(t); trail != "0 requested, 0 named, 0 dismissed, 0 audited" {
		t.Fatalf("the refusals wrote: %s", trail)
	}

	// Out of shared memory: named as the lock table with its setting, deciding nothing.
	mustExec(t, f.db, `
		CREATE FUNCTION public.lock_table_full() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'out of shared memory' USING ERRCODE = '53200'; END $$`)
	mustExec(t, f.db, `CREATE TRIGGER lock_table_full BEFORE INSERT ON unrequested_arrival_dismissals
	                    FOR EACH STATEMENT EXECUTE FUNCTION public.lock_table_full()`)
	_, _, err = f.decidePayment(t, seen, ops.ArrivalDismiss, uuid.Nil)
	requireArrivalRefusal(t, err, ops.ArrivalsExceedLockTable)
	if !strings.Contains(err.Error(), "raise max_locks_per_transaction") {
		t.Fatalf("the lock table refusal = %v, want the setting named", err)
	}
	mustExec(t, f.db, `DROP TRIGGER lock_table_full ON unrequested_arrival_dismissals`)

	// Dismissing asks neither for deposits nor for a completed history.
	if dismissed, decided, err := f.decidePayment(t, seen, ops.ArrivalDismiss, uuid.Nil); err != nil || !decided ||
		dismissed.Incidents != 4 {
		t.Fatalf("dismiss = %+v, decided %t, %v", dismissed, decided, err)
	}
}

// The console's call is decided as the person its audit row names, and only for the decision that row records.
func TestTheConsoleDecidesAPaymentsArrivalsAsThePersonItAudited(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	paid := f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(1, f.secondContract, f.stranger, f.customerC, 3_000_000),
		erc20TransferLog(2, f.secondContract, f.stranger, f.customerD, 4_000_000),
	}, nil))
	seen := f.reviewPayment(t, paid)[0]
	type recorded struct {
		action, actor, target, asset, decision, incidents, amount, review, reason string
		age                                                                       time.Duration
	}
	this := recorded{"admin_console.unrequested_arrivals.decide", "admin_user", paid.String(), f.second.String(),
		ops.ArrivalAccept, strconv.Itoa(seen.Incidents), seen.Amount, seen.Review, paymentReason, 0}
	write := func(row recorded) uuid.UUID {
		id := uuid.New()
		insert := func(writer *gorm.DB) {
			mustExec(t, writer, `
				INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state, occurred_at)
				VALUES (?, ?, 'owner@example.test', ?, 'chain_transaction', ?,
				        jsonb_build_object('chain_asset_id', ?::text, 'decision', ?::text, 'incidents', ?::text::int,
				                           'amount', ?::text, 'review', ?::text, 'reason', ?::text),
				        clock_timestamp() - make_interval(secs => ?))`, id, row.actor, row.action, row.target, row.asset,
				row.decision, row.incidents, row.amount, row.review, row.reason, row.age.Seconds())
		}
		// The console's role gets the database's clock whatever it sends, so an older row is the owner's.
		if row.age == 0 && row.actor == "admin_user" {
			testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, insert)
		} else {
			insert(f.db)
		}
		return id
	}
	for name, row := range map[string]recorded{
		"another action":    func(r recorded) recorded { r.action = "admin_console.deposit_gaps.credit"; return r }(this),
		"a worker's row":    func(r recorded) recorded { r.actor = "worker"; return r }(this),
		"another payment":   func(r recorded) recorded { r.target = uuid.NewString(); return r }(this),
		"another asset":     func(r recorded) recorded { r.asset = f.token.String(); return r }(this),
		"another decision":  func(r recorded) recorded { r.decision = ops.ArrivalDismiss; return r }(this),
		"other incidents":   func(r recorded) recorded { r.incidents = "3"; return r }(this),
		"another amount":    func(r recorded) recorded { r.amount = "7.5"; return r }(this),
		"another review":    func(r recorded) recorded { r.review = "0123456789abcdef"; return r }(this),
		"another reason":    func(r recorded) recorded { r.reason = "something else"; return r }(this),
		"an earlier record": func(r recorded) recorded { r.age = 10 * time.Minute; return r }(this),
	} {
		_, _, err := f.decidePayment(t, seen, ops.ArrivalAccept, write(row))
		if !errors.Is(err, ops.ErrInvalidUnrequestedArrival) {
			t.Errorf("%s: door = %v, want refused as invalid", name, err)
		}
	}
	if _, _, err := f.decidePayment(t, seen, ops.ArrivalAccept, uuid.New()); !errors.Is(err,
		ops.ErrInvalidUnrequestedArrival) {
		t.Errorf("an unknown audit row: door = %v, want refused as invalid", err)
	}
	if trail := f.secondTrail(t); trail != "0 requested, 0 named, 0 dismissed, 0 audited" {
		t.Fatalf("the refused console calls wrote: %s", trail)
	}

	event := write(this)
	accepted, decided, err := f.decidePayment(t, seen, ops.ArrivalAccept, event)
	if err != nil || !decided || accepted.DecidedBy != "owner@example.test" || accepted.ConsoleAuditEventID == nil ||
		*accepted.ConsoleAuditEventID != event || accepted.DecidedAt.IsZero() ||
		accepted.DecidedAt.Location() != time.UTC {
		t.Fatalf("the console's door = %+v, decided %t, %v; want the person its audit row names", accepted, decided, err)
	}
	// A second click writes its own row and answers the first decision whole, that row's id included; so does the first
	// call sent again.
	for _, console := range []uuid.UUID{write(this), event} {
		again, decided, err := f.decidePayment(t, seen, ops.ArrivalAccept, console)
		if err != nil || decided || again.ConsoleAuditEventID == nil || *again.ConsoleAuditEventID != event ||
			again.AuditEventID != accepted.AuditEventID || !again.DecidedAt.Equal(accepted.DecidedAt) ||
			again.DecidedAt.Location() != time.UTC {
			t.Fatalf("the repeat = %+v, decided %t, %v; want the first decision %+v", again, decided, err, accepted)
		}
	}
	if audited := f.scalar(t, `
		SELECT actor_id || ' ' || (metadata ->> 'console_audit_event_id') || ' ' || (metadata ->> 'api_key')
		  FROM audit_events WHERE id = ?`, accepted.AuditEventID); audited !=
		"owner@example.test "+event.String()+" operator:alice" {
		t.Fatalf("the door's audit row says %q", audited)
	}
	if got, want := f.arrivals(t), []string{"customer-c3 second 3 accepted", "customer-d4 second 4 accepted"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}
}

// The console's accept names at most ops.ConsoleAcceptArrivals arrivals, lowered here so two cross it: past the bound
// the door refuses, naming who takes it on, and changes nothing; at it, the console decides.
func TestTheConsolesAcceptNamesNoMoreArrivalsThanItsBound(t *testing.T) {
	f := seedUnrequested(t)
	paid := f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(1, f.secondContract, f.stranger, f.customerC, 3_000_000),
		erc20TransferLog(2, f.secondContract, f.stranger, f.customerD, 4_000_000),
	}, nil))
	seen := f.reviewPayment(t, paid)[0]
	audited := func() uuid.UUID {
		id := uuid.New()
		testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(console *gorm.DB) {
			mustExec(t, console, `
				INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state, occurred_at)
				VALUES (?, 'admin_user', 'owner@example.test', 'admin_console.unrequested_arrivals.decide',
				        'chain_transaction', ?,
				        jsonb_build_object('chain_asset_id', ?::text, 'decision', ?::text, 'incidents', ?::text::int,
				                           'amount', ?::text, 'review', ?::text, 'reason', ?::text),
				        clock_timestamp())`, id, paid.String(), f.second.String(), ops.ArrivalAccept,
				strconv.Itoa(seen.Incidents), seen.Amount, seen.Review, paymentReason)
		})
		return id
	}
	_, _, err := f.decidePaymentWithin(t, seen, ops.ArrivalAccept, audited(), 1)
	requireArrivalRefusal(t, err, ops.ArrivalsExceedConsole)
	if !strings.Contains(err.Error(), "the 2 arrivals") || !strings.Contains(err.Error(), "for the engineers") {
		t.Fatalf("the refusal = %v, want the arrivals counted and who takes it on named", err)
	}
	if trail := f.secondTrail(t); trail != "0 requested, 0 named, 0 dismissed, 0 audited" {
		t.Fatalf("the refused accept wrote: %s", trail)
	}
	if accepted, decided, err := f.decidePaymentWithin(t, seen, ops.ArrivalAccept, audited(), 2); err != nil || !decided ||
		accepted.Incidents != 2 {
		t.Fatalf("an accept at the bound = %+v, decided %t, %v", accepted, decided, err)
	}
}

// Each malformed request is refused before any row is read; an unknown payment is named as one.
func TestThePaymentDoorValidatesItsRequest(t *testing.T) {
	t.Parallel()
	f := seedUnrequested(t)
	paid := f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(1, f.secondContract, f.stranger, f.customerC, 3_000_000)}, nil))
	seen := f.reviewPayment(t, paid)[0]
	for name, tc := range map[string]struct {
		edit func(*ops.PaymentArrivals)
		want error
	}{
		"no incidents":       {func(p *ops.PaymentArrivals) { p.Incidents = 0 }, ops.ErrInvalidUnrequestedArrival},
		"a zero amount":      {func(p *ops.PaymentArrivals) { p.Amount = "0" }, ops.ErrInvalidUnrequestedArrival},
		"a short review":     {func(p *ops.PaymentArrivals) { p.Review = "0123" }, ops.ErrInvalidUnrequestedArrival},
		"no asset":           {func(p *ops.PaymentArrivals) { p.ChainAssetID = uuid.Nil }, ops.ErrInvalidUnrequestedArrival},
		"an unknown payment": {func(p *ops.PaymentArrivals) { p.TransactionID = uuid.New() }, ops.ErrUnrequestedArrivalNotFound},
	} {
		request := seen
		tc.edit(&request)
		if _, _, err := f.decidePayment(t, request, ops.ArrivalDismiss, uuid.Nil); !errors.Is(err, tc.want) {
			t.Errorf("%s: door = %v, want %v", name, err, tc.want)
		}
	}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if _, err := ops.ReviewPaymentArrivals(t.Context(), runtime, uuid.New()); !errors.Is(err,
			ops.ErrUnrequestedArrivalNotFound) {
			t.Errorf("reviewing an unknown payment = %v", err)
		}
	})
	if trail := f.secondTrail(t); trail != "0 requested, 0 named, 0 dismissed, 0 audited" {
		t.Fatalf("the refused calls wrote: %s", trail)
	}
}

// On Tron, as ResolveArrival there: the payment door names the address's life before its floor and the other
// payment's arrival at it, and credits only what the address still holds of it.
func TestThePaymentDoorNetsTheAddressLifeBeforeItsFloor(t *testing.T) {
	t.Parallel()
	f := seedTronUnrequested(t)
	t1 := f.addresses["t1"]
	f.setHistory(t, "t1", 200, "completed")
	f.confirm(t, 100, f.treasury, trxTransfer(t1, "1000000"))
	f.confirm(t, 110, f.stranger, trxTransfer(t1, "10000000"))
	spend := trxTransfer(f.stranger, "8000000")
	spend.FeeSun = "500000"
	f.confirm(t, 120, t1, spend)
	f.confirm(t, 200, f.treasury, trxTransfer(t1, "300000"))
	paid := f.confirm(t, 210, f.stranger, trxTransfer(t1, "2000000"))

	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		seen, err := ops.ReviewPaymentArrivals(t.Context(), runtime, paid)
		if err != nil || len(seen.Arrivals) != 1 || seen.Arrivals[0].ChainAssetID != f.native || seen.Arrivals[0].Incidents != 1 ||
			seen.Arrivals[0].Amount != "12" || seen.Arrivals[0].Shared != 1 || seen.Arrivals[0].SharedAmount != "10" {
			t.Fatalf("the review = %+v, %v; want T1's 12, 10 of it another payment's", seen, err)
		}
		resolved, decided, err := ops.ResolvePaymentArrivals(t.Context(), runtime, ops.ResolvePaymentArrivalsRequest{
			TransactionID: paid, ChainAssetID: f.native, Outcome: ops.ArrivalAccept, ExpectedIncidents: 1,
			ExpectedAmount: "12", Review: seen.Arrivals[0].Review, Operator: "operator:alice", Reason: paymentReason,
		})
		if err != nil || !decided || resolved.Amount != "4.5" || resolved.Transactions != 4 {
			t.Fatalf("accept = %+v, decided %t, %v; want 4.5 over the four transactions before the floor and the "+
				"payment", resolved, decided, err)
		}
	})
	f.drain(t, 210)
	if ledgerNet, held := f.trxAt(t, "t1"); ledgerNet != "4.5" || held != "4.8" {
		t.Fatalf("the ledger nets %s TRX at T1, which holds %s; want 4.5 of the 4.8, our top-up at the floor left out",
			ledgerNet, held)
	}
}
