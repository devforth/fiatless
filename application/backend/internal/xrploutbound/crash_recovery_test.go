package xrploutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// crashLease is short enough to lapse inside a test and long enough for one
// signing to commit under load. It cannot be shortened after the fact:
// protect_withdrawal_lease_fence refuses any decrease of a running lease's
// expiry, which is exactly the fence that stops a second replica from stealing
// live work — so a crash fixture has to let the clock do it.
const crashLease = 3 * time.Second

// claimAndCrash abandons a claimed withdrawal the way a killed process does: the
// row stays in `signing`, its holds stay active, and its lease runs out with
// nobody left to release it.
func (f *fixture) claimAndCrash(t *testing.T, sign bool) PreparedTransaction {
	t.Helper()
	execution, err := f.store.Claim(
		context.Background(), "worker-1", []uuid.UUID{f.blockchainID}, crashLease)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	var prepared PreparedTransaction
	if sign {
		prepared, err = f.store.PrepareSignedTransaction(
			context.Background(), execution.Lease, f.signer, f.request(7, 1000))
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
	}
	f.awaitLeaseExpiry(t)
	return prepared
}

// awaitLeaseExpiry waits for the DATABASE to consider the lease expired. Go's
// clock never decides: the recovery predicate compares lease_expires_at against
// clock_timestamp(), and an application clock a few milliseconds ahead would
// make this test pass against a lane that had not yet become eligible.
func (f *fixture) awaitLeaseExpiry(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if f.scalar(t, `
			SELECT (lease_expires_at < clock_timestamp())::text
			  FROM withdrawals WHERE id = ?`, f.withdrawalID) == "true" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the signing lease never expired")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (f *fixture) recover(t *testing.T) error {
	t.Helper()
	// No retry delay: a deferred next_attempt_at would make the claim that
	// follows look like no work at all.
	return f.store.Recover(
		context.Background(), "recovery-1", []uuid.UUID{f.blockchainID}, 0)
}

func (f *fixture) activeHolds(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'`, f.withdrawalID)
}

func (f *fixture) status(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID)
}

// TestACrashBeforeSigningIsRecovered.
//
// The likeliest crash of all: the claim committed, the signing transaction never
// did. Nothing was signed, so nothing can ever land — but Claim reads only
// `queued`, so no lane would look at this row again, and the reaper refuses it
// too once anything about it looks signed. It would hold the customer's balance
// forever.
func TestACrashBeforeSigningIsRecovered(t *testing.T) {
	f := newFixture(t)
	f.claimAndCrash(t, false)

	if err := f.recover(t); err != nil {
		t.Fatalf("recover a claim that never signed: %v", err)
	}
	if got := f.status(t); got != "queued" {
		t.Fatalf("withdrawal is %s, want requeued", got)
	}
	if got := f.scalar(t, `SELECT last_error FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != unsignedClaimCode {
		t.Fatalf("last_error = %q, want %q — which crash it was is only "+
			"distinguishable here", got, unsignedClaimCode)
	}
	// And the lane picks it straight back up.
	if _, err := f.store.Claim(context.Background(), "worker-2",
		[]uuid.UUID{f.blockchainID}, 5*time.Minute); err != nil {
		t.Fatalf("claim the recovered withdrawal: %v", err)
	}
}

// TestACrashBetweenSigningAndSubmittingParksUntilSomethingIsProven.
//
// This is the state the audit called unrecoverable, and it is the one that must
// NOT be resolved eagerly. The transaction was signed and may have been sent; a
// requeue would re-sign, and once the window closed that second signature would
// carry a new sequence. Two includable transactions, one obligation.
//
// So while the evidence is silent the row stays exactly where it is, holds
// intact — and the moment this deployment has ingested past the window with
// nothing carrying the hash, it goes back to the queue.
func TestACrashBetweenSigningAndSubmittingParksUntilSomethingIsProven(t *testing.T) {
	f := newFixture(t)
	f.claimAndCrash(t, true)

	if err := f.recover(t); !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("recovery with nothing proven = %v, want ErrNothingToRecover", err)
	}
	if got := f.status(t); got != "signing" {
		t.Fatalf("withdrawal is %s, want left in signing", got)
	}
	if got := f.activeHolds(t); got != "2" {
		t.Fatalf("active holds = %s, want both kept while the transaction may "+
			"still be included", got)
	}
	// One ledger short of the window is still silence.
	f.ingestThrough(t, 1019)
	if err := f.recover(t); !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("recovery one ledger short = %v, want ErrNothingToRecover", err)
	}

	f.ingestThrough(t, 1020)
	if err := f.recover(t); err != nil {
		t.Fatalf("recover a provably unsent signing: %v", err)
	}
	if got := f.status(t); got != "queued" {
		t.Fatalf("withdrawal is %s, want requeued", got)
	}
	if got := f.activeHolds(t); got != "0" {
		t.Fatalf("active holds = %s after recovery, want none", got)
	}
	// The re-sign the recovery exists to enable: a new sequence, past the old
	// window, with nothing carrying the old hash.
	retry := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), retry.Lease, f.signer, f.request(8, 1021))
	if err != nil {
		t.Fatalf("re-signing after a proven non-send must be allowed: %v", err)
	}
	if prepared.AccountSequence != 8 {
		t.Fatalf("re-signed at sequence %d, want the account's 8",
			prepared.AccountSequence)
	}
}

// TestACrashAfterSubmittingAdoptsTheTransactionItFinds.
//
// The process submitted and died before it could record the outcome. The row
// says `signing`; the chain says the money left. Nothing in the old lane read
// the chain for a `signing` row, so the customer was debited nothing, the holds
// never cleared, and a payment that really happened had no withdrawal attached
// to it.
//
// The hash is exact evidence, so recovery adopts it: the row joins the ordinary
// path at `broadcast`, where settlement already claims by hash.
func TestACrashAfterSubmittingAdoptsTheTransactionItFinds(t *testing.T) {
	f := newFixture(t)
	prepared := f.claimAndCrash(t, true)
	f.observeInclusion(t, prepared.TxHash, prepared.FeeDrops)

	if err := f.recover(t); err != nil {
		t.Fatalf("adopt the landed transaction: %v", err)
	}
	if got := f.status(t); got != "broadcast" {
		t.Fatalf("withdrawal is %s, want broadcast", got)
	}
	if got := f.scalar(t, `SELECT tx_hash FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != prepared.TxHash {
		t.Fatalf("adopted tx_hash %q, want the signed %q", got, prepared.TxHash)
	}
	// Nothing may re-sign it now, and settlement finishes it exactly as if the
	// submit had been recorded.
	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle the adopted withdrawal: %v", err)
	}
	if got := f.status(t); got != "confirmed" {
		t.Fatalf("withdrawal is %s, want confirmed", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM project_asset_postings
		 WHERE withdrawal_id = ? AND source_type = 'withdrawal_settlement'
	`, f.withdrawalID); got != "2" {
		t.Fatalf("settlement postings = %s, want principal and network fee", got)
	}
}

// TestATefAlreadyParksAndThenSettles is the engine-result half of the same
// defect, and the reason tefALREADY may not be treated as a rejection.
//
// "The same exact transaction has already been applied" means our own hash is
// landing right now. The old classification called that a rejection, requeued
// the withdrawal, and left a landed transaction outside settlement entirely.
func TestATefAlreadyParksAndThenSettles(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	// The real classifier decides, so a regression there fails here too.
	outcome, err := f.store.Broadcast(context.Background(), prepared, time.Second,
		func(context.Context, string) (SendOutcome, string, error) {
			return classifyEngineResult("tefALREADY"), "",
				errors.New("XRPL submit was ambiguous: tefALREADY")
		})
	if err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	if outcome == SendRejected {
		t.Fatal("tefALREADY requeued a withdrawal whose transaction is landing")
	}
	if got := f.status(t); got != "broadcast" {
		t.Fatalf("withdrawal is %s after tefALREADY, want parked in broadcast", got)
	}

	f.observeInclusion(t, prepared.TxHash, prepared.FeeDrops)
	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle after tefALREADY: %v", err)
	}
	if got := f.status(t); got != "confirmed" {
		t.Fatalf("withdrawal is %s, want confirmed", got)
	}
}

// TestARequeuedWithdrawalWhoseTransactionLandedIsAdopted.
//
// A node may reject a submit and be describing a DIFFERENT copy of it — the
// duplicate it saw second — while the first is landing. The requeue was already
// committed by then, so the row sits in `queued` with a transaction on chain,
// where migration 44 refuses it every further signing and the reaper refuses to
// close it. Only exact evidence gets it out.
func TestARequeuedWithdrawalWhoseTransactionLandedIsAdopted(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, 0,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendRejected, "", errors.New("tefBAD_SIGNATURE")
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	if got := f.status(t); got != "queued" {
		t.Fatalf("withdrawal is %s after a rejection, want queued", got)
	}
	f.observeInclusion(t, prepared.TxHash, prepared.FeeDrops)

	if err := f.recover(t); err != nil {
		t.Fatalf("adopt from queued: %v", err)
	}
	if got := f.status(t); got != "broadcast" {
		t.Fatalf("withdrawal is %s, want adopted into broadcast", got)
	}
	if got := f.scalar(t, `
		SELECT coalesce(lease_owner, '') FROM withdrawals WHERE id = ?
	`, f.withdrawalID); got != "" {
		t.Fatalf("adopted withdrawal still holds lease owner %q", got)
	}
	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle the adopted withdrawal: %v", err)
	}
	if got := f.status(t); got != "confirmed" {
		t.Fatalf("withdrawal is %s, want confirmed", got)
	}
}

// TestAdoptionMayOnlyCarryTheHashThatLanded.
//
// A withdrawal that was re-signed at the same sequence holds two intents, and at
// most one of them can be on chain. The transition therefore checks the hash
// BEING WRITTEN, not merely that some hash of this withdrawal landed: adopting
// the other one would publish a transaction identity that does not exist, to the
// merchant and to every downstream reader of the row.
//
// This is asserted against the database directly, because the recovery lane
// selects the landed hash and so could never produce the wrong one — which is
// exactly the situation in which a rule quietly stops being enforced.
func TestAdoptionMayOnlyCarryTheHashThatLanded(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	landed, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("first prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), landed, 0,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendRejected, "", errors.New("temMALFORMED")
		}); err != nil {
		t.Fatalf("first broadcast: %v", err)
	}
	// A second signature at the same sequence: legal, and mutually exclusive with
	// the first on chain.
	retry := f.claim(t)
	other, err := f.store.PrepareSignedTransaction(
		context.Background(), retry.Lease, f.signer, f.request(7, 1005))
	if err != nil {
		t.Fatalf("re-sign: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), other, 0,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendRejected, "", errors.New("temMALFORMED")
		}); err != nil {
		t.Fatalf("second broadcast: %v", err)
	}
	// The FIRST one is what actually landed.
	f.observeInclusion(t, landed.TxHash, landed.FeeDrops)

	err = f.db.Exec(`
		UPDATE withdrawals
		   SET status = 'broadcast', tx_hash = ?, broadcast_at = clock_timestamp(),
		       next_attempt_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'queued'`, other.TxHash, f.withdrawalID).Error
	if err == nil {
		t.Fatal("a withdrawal adopted a hash that is not on chain")
	}
	assertPostgresRefusal(t, err, "23514",
		"invalid withdrawal status transition queued -> broadcast")

	// And the lane adopts the one that did land.
	if err := f.recover(t); err != nil {
		t.Fatalf("adopt the landed transaction: %v", err)
	}
	if got := f.scalar(t, `SELECT tx_hash FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != landed.TxHash {
		t.Fatalf("adopted %q, want the hash on chain %q", got, landed.TxHash)
	}
}

// TestAnExhaustedSignedWithdrawalIsClosedOnProofAndNotOnCount.
//
// The generic reaper refuses any withdrawal with a signed intent, and it is
// right to: whether a signed transaction can still land is a chain-specific
// question. On XRPL it has an answer, so this lane closes the row itself —
// releasing the holds, which is the whole point. Without it, an exhausted signed
// withdrawal reduces the project's spendable balance permanently.
//
// Note what closes it: the absence proof. The attempt count only decides whether
// the outcome is a requeue or a terminal failure.
func TestAnExhaustedSignedWithdrawalIsClosedOnProofAndNotOnCount(t *testing.T) {
	f := newFixture(t)
	// The attempt count itself may only move on a fenced claim — the schema says
	// so — so exhaustion is set up the way an operator would: this withdrawal
	// gets one delivery attempt, and the claim below spends it.
	mustExec(t, f.db, `
		UPDATE withdrawals SET max_attempts = 1, updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID)
	f.park(t)
	if got := f.scalar(t, `
		SELECT (attempt_count >= max_attempts)::text FROM withdrawals WHERE id = ?
	`, f.withdrawalID); got != "true" {
		t.Fatal("the fixture did not actually spend the withdrawal's last attempt")
	}

	// Exhausted, but nothing yet proves the transaction did not land. Closing it
	// here would abandon a payment that may still be in flight.
	if err := f.recover(t); !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("exhaustion without proof = %v, want ErrNothingToRecover", err)
	}
	if got := f.status(t); got != "broadcast" {
		t.Fatalf("withdrawal is %s, want still parked", got)
	}
	if got := f.activeHolds(t); got != "2" {
		t.Fatalf("active holds = %s, want both kept", got)
	}

	f.ingestThrough(t, 1020)
	if err := f.recover(t); err != nil {
		t.Fatalf("close the exhausted withdrawal: %v", err)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawals
		 WHERE id = ? AND status = 'failed' AND failure_code = ?
		   AND failure_retryable = FALSE AND completed_at IS NOT NULL
		   AND tx_hash IS NULL
	`, f.withdrawalID, exhaustedCode); got != "1" {
		t.Fatalf("the exhausted withdrawal did not close terminally: %s", f.status(t))
	}
	if got := f.activeHolds(t); got != "0" {
		t.Fatalf("active holds = %s after closure, want none — a hold on a "+
			"terminal withdrawal reduces spendable balance forever", got)
	}
	// Terminal means terminal: the loop does not pick it up again.
	if err := f.recover(t); !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("second recovery pass = %v, want ErrNothingToRecover", err)
	}
}

// TestAQueuedWithdrawalWithAttemptsLeftIsNotTouched.
//
// Recovery must not compete with the lane. A queued withdrawal that still has
// attempts is ordinary work, and requeueing it every cycle would be a busy loop
// that keeps resetting the backoff the retry policy just set.
func TestAQueuedWithdrawalWithAttemptsLeftIsNotTouched(t *testing.T) {
	f := newFixture(t)
	f.park(t)
	f.ingestThrough(t, 1020)
	if err := f.recover(t); err != nil {
		t.Fatalf("requeue the parked withdrawal: %v", err)
	}
	if got := f.status(t); got != "queued" {
		t.Fatalf("withdrawal is %s, want requeued", got)
	}
	if err := f.recover(t); !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("recovery of a healthy queued withdrawal = %v, "+
			"want ErrNothingToRecover", err)
	}
}

// TestALiveLeaseIsLeftAlone. An unexpired lease means a worker may be between
// its submit and its record; taking the row from it would invalidate the fencing
// token it is about to write with, and the submit's outcome would be lost.
func TestALiveLeaseIsLeftAlone(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	if _, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000)); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	f.ingestThrough(t, 1020)

	if err := f.recover(t); !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("recovery under a live lease = %v, want ErrNothingToRecover", err)
	}
	if got := f.status(t); got != "signing" {
		t.Fatalf("withdrawal is %s, want left to its live worker", got)
	}
}

// TestARevertedTransactionIsNotALanding.
//
// Adoption joins chain_transactions on the exact signed hash. Without a state
// filter a REVERTED row satisfies that join, so the withdrawal would follow a
// transaction that is not on the chain into `broadcast`, and settlement would
// then work from it.
//
// On XRPL this row should be unreachable at all: a validated ledger is final,
// which is why this lane never rewinds one. That is precisely why the filter
// belongs here rather than being assumed away — if the scanner ever writes it,
// the truthful outcome is that the withdrawal stays put and an operator looks,
// not that the lane quietly adopts a contradiction.
func TestARevertedTransactionIsNotALanding(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, 0,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendRejected, "", errors.New("tefBAD_SIGNATURE")
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	f.observeInclusion(t, prepared.TxHash, prepared.FeeDrops)
	// The confirmation counters travel with the state: the schema refuses a
	// reverted row that still claims its confirmations.
	mustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = 'reverted', reverted_at = now(),
		       inclusion_block_id = NULL, inclusion_position = NULL,
		       inclusion_block_hash = NULL,
		       current_confirmation_count = 0,
		       remaining_confirmation_count = required_confirmation_count,
		       progress_percent = 0, confirmation_calculated_at = now(),
		       updated_at = now()
		 WHERE blockchain_id = ? AND tx_hash = ?`,
		f.blockchainID, prepared.TxHash)

	// Recovery must find nothing to adopt. It may legitimately do nothing at
	// all, or requeue if absence is provable — what it must NOT do is treat the
	// reverted row as the transaction landing.
	_ = f.recover(t)
	if got := f.status(t); got == "broadcast" {
		t.Fatal("a reverted transaction was adopted as a landing")
	}
	if got := f.scalar(t, `
		SELECT coalesce(tx_hash, '') FROM withdrawals WHERE id = ?
	`, f.withdrawalID); got == prepared.TxHash {
		t.Fatalf("the withdrawal carries the reverted hash %q", got)
	}
}
