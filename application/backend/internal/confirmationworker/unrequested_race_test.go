package confirmationworker

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// 6 confirmed while the token was pending, then EnableAsset; a second payment of 2 is written, not confirmed.
func seedEnabledAfterPayment(t *testing.T) unrequestedFixture {
	t.Helper()
	f := seedUnrequested(t)
	f.admit(t, f.second)
	f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(5, f.secondContract, f.stranger, f.customerC, 6_000_000)}, nil))
	f.enable(t, f.second)
	writeAsScanner(t, f.db, f.blockchainID, f.payAt(t, 101, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(5, f.secondContract, f.stranger, f.customerC, 2_000_000)}, nil), f.addressMode())
	testutil.MoveCheckpoint(t, f.db, f.blockchainID, chainevm.Stream, 101)
	if got := f.arrivals(t); len(got) != 0 {
		t.Fatalf("premise: nothing raised yet, got %q", got)
	}
	return f
}

func waitFor(t *testing.T, what string, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("%s never returned", what)
	}
}

// The pass waits on the wallet's lock behind a confirmation held open, then counts both payments.
func TestThePassWaitsForAConfirmationAndCountsIt(t *testing.T) {
	t.Parallel()
	f := seedEnabledAfterPayment(t)
	held := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { held.Rollback() })
	processor, err := NewProcessor(held, "confirmation-before-the-pass")
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(t.Context(), f.blockchainID, chainevm.Stream); err != nil {
		t.Fatalf("confirm the second payment: %v", err)
	}
	pass, raised := runtimeConnection(t, f.db), make(chan error, 1)
	go func() { raised <- depositrecon.RaiseArrivals(context.Background(), pass, f.blockchainID) }()
	waitForBlockedSession(t, f.db)
	if err := held.Commit().Error; err != nil {
		t.Fatalf("commit the confirmation: %v", err)
	}
	waitFor(t, "the pass", raised)
	if got, want := f.arrivals(t), []string{"customer-c3 second 8 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}
}

// A confirmation waits behind the pass held open, then counts both payments.
func TestAConfirmationWaitsForThePassAndCountsIt(t *testing.T) {
	t.Parallel()
	f := seedEnabledAfterPayment(t)
	held := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { held.Rollback() })
	if err := depositrecon.RaiseArrivals(t.Context(), held, f.blockchainID); err != nil {
		t.Fatalf("the held pass: %v", err)
	}
	worker, drained := runtimeConnection(t, f.db), make(chan error, 1)
	go func() {
		processor, err := NewProcessor(worker, "confirmation-after-the-pass")
		if err == nil {
			_, err = Drain(context.Background(), processor, f.blockchainID, chainevm.Stream, 10)
		}
		drained <- err
	}()
	waitForBlockedSession(t, f.db)
	if err := held.Commit().Error; err != nil {
		t.Fatalf("commit the pass: %v", err)
	}
	waitFor(t, "the confirmation", drained)
	if got, want := f.arrivals(t), []string{"customer-c3 second 8 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}
}

// Two replicas' passes open one incident: the second waits on the wallet's lock and finds the first's.
func TestTwoReplicasRaiseAMissingIncidentOnce(t *testing.T) {
	t.Parallel()
	f := seedEnabledAfterPayment(t)
	held := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { held.Rollback() })
	if err := depositrecon.RaiseArrivals(t.Context(), held, f.blockchainID); err != nil {
		t.Fatalf("the first replica's pass: %v", err)
	}
	replica, raised := runtimeConnection(t, f.db), make(chan error, 1)
	go func() { raised <- depositrecon.RaiseArrivals(context.Background(), replica, f.blockchainID) }()
	waitForBlockedSession(t, f.db)
	if err := held.Commit().Error; err != nil {
		t.Fatalf("commit the first pass: %v", err)
	}
	waitFor(t, "the second replica's pass", raised)
	if got, want := f.arrivals(t), []string{"customer-c3 second 6 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}
}

// An open incident left stale while the token was quarantined: 10 raised, then a reorg took 3.
func seedStaleIncident(t *testing.T) unrequestedFixture {
	t.Helper()
	f := seedUnrequested(t)
	f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 7_000_000)}, nil))
	taken := f.payAt(t, 101, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(4, f.contract, f.stranger, f.customerC, 3_000_000)}, nil)
	takenID := f.confirmPayment(t, taken)
	mustExec(t, f.db, `UPDATE chain_assets SET state = 'quarantined', reason_code = 'delisted_by_operator',
	                    deposit_enabled = false, withdraw_enabled = false WHERE id = ?`, f.token)
	f.reorg(t, takenID, taken.Block.Hash)
	mustExec(t, f.db, `UPDATE chain_assets SET state = 'active', reason_code = NULL, deposit_enabled = true,
	                    withdraw_enabled = true WHERE id = ?`, f.token)
	if got, want := f.arrivals(t), []string{"customer-c3 token 10 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("premise: a stale incident, got %q want %q", got, want)
	}
	return f
}

// The pass waits behind the door held open, then finds the money decided; the 7 is posted once.
func TestThePassWaitsForTheDoorAndRaisesNothingItDecided(t *testing.T) {
	t.Parallel()
	f := seedStaleIncident(t)
	held := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { held.Rollback() })
	// The operator saw the 7 that unrequested_arrivals lists; the stale row still reads 10.
	incident := f.incident(t, f.depositC, f.token, "open")
	if accepted, decided, err := ops.ResolveArrival(t.Context(), held, ops.ResolveArrivalRequest{
		IncidentID: incident, Outcome: ops.ArrivalAccept, ExpectedAmount: "7", Review: arrivalReview(t, f.db, incident),
		Operator: "operator:alice", Reason: "the stranger's token"}); err != nil || !decided || accepted.Amount != "7" {
		t.Fatalf("accept = %+v, decided %t, %v; want 7", accepted, decided, err)
	}
	pass, raised := runtimeConnection(t, f.db), make(chan error, 1)
	go func() { raised <- depositrecon.RaiseArrivals(context.Background(), pass, f.blockchainID) }()
	waitForBlockedSession(t, f.db)
	if err := held.Commit().Error; err != nil {
		t.Fatalf("commit the accept: %v", err)
	}
	waitFor(t, "the pass", raised)
	f.drain(t, f.block(t, 100))
	f.drain(t, f.block(t, 100))
	if got, want, series := f.arrivals(t), []string{"customer-c3 token 7 accepted"}, f.series(t); !reflect.DeepEqual(got, want) || series != "" {
		t.Fatalf("incidents = %q (series %q), want %q and none open", got, series, want)
	}
	if got, want := f.tokenPostings(t), []string{"7 credit"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("token postings = %q, want %q", got, want)
	}
}

// The door refuses the 10 the stale row reads, naming the 7; run with the 7, it waits behind the pass held open and
// decides its count. The 7 is posted once.
func TestTheDoorWaitsForThePassAndDecidesItsCount(t *testing.T) {
	t.Parallel()
	f := seedStaleIncident(t)
	incident := f.incident(t, f.depositC, f.token, "open")
	_, _, err := f.resolveSeen(t, incident, ops.ArrivalAccept, "10")
	requireArrivalRefusal(t, err, ops.ArrivalChanged)
	if !strings.Contains(err.Error(), "7 is undecided at the address now, not 10") {
		t.Fatalf("the refusal %q does not name the 7", err)
	}
	held := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { held.Rollback() })
	if err := depositrecon.RaiseArrivals(t.Context(), held, f.blockchainID); err != nil {
		t.Fatalf("the held pass: %v", err)
	}
	door, accepted, review := runtimeConnection(t, f.db), make(chan error, 1), arrivalReview(t, f.db, incident)
	var decision ops.ResolvedArrival
	go func() {
		var err error
		decision, _, err = ops.ResolveArrival(context.Background(), door, ops.ResolveArrivalRequest{IncidentID: incident,
			Outcome: ops.ArrivalAccept, ExpectedAmount: "7", Review: review, Operator: "operator:alice",
			Reason: "the stranger's token"})
		accepted <- err
	}()
	waitForBlockedSession(t, f.db)
	if err := held.Commit().Error; err != nil {
		t.Fatalf("commit the pass: %v", err)
	}
	waitFor(t, "the accept", accepted)
	f.drain(t, f.block(t, 100))
	if decision.Amount != "7" || decision.Status != "accepted" {
		t.Fatalf("the door decided %+v, want 7 accepted", decision)
	}
	if got, want := f.arrivals(t), []string{"customer-c3 token 7 accepted"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}
	if got, want := f.tokenPostings(t), []string{"7 credit"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("token postings = %q, want %q", got, want)
	}
}
