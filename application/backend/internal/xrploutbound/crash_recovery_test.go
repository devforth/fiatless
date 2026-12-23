package xrploutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/withdrawalreaper"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Must lapse on its own: protect_withdrawal_lease_fence refuses shortening a running lease.
const crashLease = 3 * time.Second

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

// The database's clock decides expiry; an app clock slightly ahead would pass too early.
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
	// No retry delay, or the claim that follows would see no work.
	return f.store.Recover(
		context.Background(), "recovery-1", []uuid.UUID{f.blockchainID}, 0, untouchedTreasury)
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

// The recovery requeues the claim it judged: under a later claim's fence it changes nothing, its holds included.
func TestAStrandedPayoutIsRequeuedOnlyUnderTheFenceItWasReadAt(t *testing.T) {
	f := newFixture(t)
	f.claimAndCrash(t, true)
	f.ingestThrough(t, closedAfter(1020))
	read := strandedWithdrawal{WithdrawalID: f.withdrawalID, BlockchainID: f.blockchainID, Status: "signing"}
	if err := f.db.Raw(`SELECT lease_fencing_token - 1 FROM withdrawals WHERE id = ?`, f.withdrawalID).
		Row().Scan(&read.Fence); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		return requeueStranded(tx, read, "recovery-1", 0)
	}); !errors.Is(err, ErrStateConflict) {
		t.Fatalf("a requeue at a passed fence = %v, want ErrStateConflict", err)
	}
	if status, holds := f.status(t), f.activeHolds(t); status != "signing" || holds != "2" {
		t.Fatalf("the refused requeue left the payout %s with %s active holds, want signing with both", status, holds)
	}
}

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
	if _, err := f.store.Claim(context.Background(), "worker-2",
		[]uuid.UUID{f.blockchainID}, 5*time.Minute); err != nil {
		t.Fatalf("claim the recovered withdrawal: %v", err)
	}
}

// On its last attempt too the lane only requeues a claim that never signed: the reaper fails it, keeping which crash.
func TestACrashBeforeSigningOnTheLastAttemptIsTheReapersToFail(t *testing.T) {
	f := newFixture(t)
	mustExec(t, f.db, `UPDATE withdrawals SET max_attempts = 1, updated_at = clock_timestamp() WHERE id = ?`,
		f.withdrawalID)
	f.claimAndCrash(t, false)
	if err := f.recover(t); err != nil {
		t.Fatalf("recover a claim that never signed: %v", err)
	}
	const outcome = `SELECT status || '/' || COALESCE(failure_code, '-') || '/' || attempt_count || '/' || last_error
		FROM withdrawals WHERE id = ?`
	if got, want := f.scalar(t, outcome, f.withdrawalID), "queued/-/1/"+unsignedClaimCode; got != want {
		t.Fatalf("after the lane: %s, want %s", got, want)
	}
	reaper, err := withdrawalreaper.NewStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	if failed, err := reaper.FailExhausted(context.Background(), []uuid.UUID{f.blockchainID}, 10); err != nil ||
		failed != 1 {
		t.Fatalf("the reaper failed %d (%v), want the spent claim", failed, err)
	}
	if got, want := f.scalar(t, outcome, f.withdrawalID), "failed/"+exhaustedCode+"/1/"+unsignedClaimCode; got != want {
		t.Fatalf("after the reaper: %s, want %s", got, want)
	}
}

// A signed, maybe-sent transaction stays parked until ingestion passes its window without it.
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
	f.ingestThrough(t, closedAfter(1020)-1)
	if err := f.recover(t); !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("recovery one ledger short = %v, want ErrNothingToRecover", err)
	}

	f.ingestThrough(t, closedAfter(1020))
	if err := f.recover(t); err != nil {
		t.Fatalf("recover a provably unsent signing: %v", err)
	}
	if got := f.status(t); got != "queued" {
		t.Fatalf("withdrawal is %s, want requeued", got)
	}
	if got := f.activeHolds(t); got != "0" {
		t.Fatalf("active holds = %s after recovery, want none", got)
	}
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
	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle the adopted withdrawal: %v", err)
	}
	if got := f.status(t); got != "confirmed" {
		t.Fatalf("withdrawal is %s, want confirmed", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM ledger_postings
		 WHERE withdrawal_id = ? AND source_type = 'withdrawal_settlement'
	`, f.withdrawalID); got != "2" {
		t.Fatalf("settlement postings = %s, want principal and network fee", got)
	}
}

func TestATefAlreadyParksAndThenSettles(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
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

// A rejection can describe a duplicate copy while the first copy is landing.
func TestARequeuedWithdrawalWhoseTransactionLandedIsAdopted(t *testing.T) {
	t.Parallel()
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

// Asserted on the database directly: the lane selects the landed hash, so it could never write the wrong one.
func TestAdoptionMayOnlyCarryTheHashThatLanded(t *testing.T) {
	t.Parallel()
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

	if err := f.recover(t); err != nil {
		t.Fatalf("adopt the landed transaction: %v", err)
	}
	if got := f.scalar(t, `SELECT tx_hash FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != landed.TxHash {
		t.Fatalf("adopted %q, want the hash on chain %q", got, landed.TxHash)
	}
}

func TestAnExhaustedSignedWithdrawalIsClosedOnProofAndNotOnCount(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// attempt_count moves only on a fenced claim, so lower max_attempts and let the claim spend it.
	mustExec(t, f.db, `
		UPDATE withdrawals SET max_attempts = 1, updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID)
	f.park(t)
	if got := f.scalar(t, `
		SELECT (attempt_count >= max_attempts)::text FROM withdrawals WHERE id = ?
	`, f.withdrawalID); got != "true" {
		t.Fatal("the fixture did not actually spend the withdrawal's last attempt")
	}

	if err := f.recover(t); !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("exhaustion without proof = %v, want ErrNothingToRecover", err)
	}
	if got := f.status(t); got != "broadcast" {
		t.Fatalf("withdrawal is %s, want still parked", got)
	}
	if got := f.activeHolds(t); got != "2" {
		t.Fatalf("active holds = %s, want both kept", got)
	}

	f.ingestThrough(t, closedAfter(1020))
	if err := f.recover(t); err != nil {
		t.Fatalf("close the exhausted withdrawal: %v", err)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawals
		 WHERE id = ? AND status = 'failed' AND failure_code = ?
		   AND completed_at IS NOT NULL
		   AND tx_hash IS NULL
	`, f.withdrawalID, exhaustedCode); got != "1" {
		t.Fatalf("the exhausted withdrawal did not close terminally: %s", f.status(t))
	}
	if got := f.activeHolds(t); got != "0" {
		t.Fatalf("active holds = %s after closure, want none — a hold on a "+
			"terminal withdrawal reduces spendable balance forever", got)
	}
	if err := f.recover(t); !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("second recovery pass = %v, want ErrNothingToRecover", err)
	}
}

// While a recovery is open a dead last send waits queued, holding nothing, and fails once the recovery is accepted.
func TestAnExhaustedSignedWithdrawalWaitsForAnOpenRecovery(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	mustExec(t, f.db, `
		UPDATE withdrawals SET max_attempts = 1, updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID)
	f.park(t)
	f.ingestThrough(t, closedAfter(1020))
	accept := testutil.OpenRecoveryHold(t, f.db)
	if err := f.recover(t); err != nil {
		t.Fatalf("recover the dead last send during the recovery: %v", err)
	}
	if got := f.status(t) + " holds=" + f.activeHolds(t); got != "queued holds=0" {
		t.Fatalf("during the recovery the dead last send is %s, want queued holds=0", got)
	}
	if err := f.recover(t); !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("a second recovery pass during the recovery = %v, want ErrNothingToRecover", err)
	}
	accept()
	if err := f.recover(t); err != nil {
		t.Fatalf("close the exhausted withdrawal once the recovery is accepted: %v", err)
	}
	if got := f.scalar(t, `SELECT status || ' ' || failure_code FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "failed "+exhaustedCode {
		t.Fatalf("after the accept the payout is %s, want failed %s", got, exhaustedCode)
	}
}

func TestAQueuedWithdrawalWithAttemptsLeftIsNotTouched(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.park(t)
	f.ingestThrough(t, closedAfter(1020))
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

// A live lease may be a worker between its submit and its record.
func TestALiveLeaseIsLeftAlone(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	execution := f.claim(t)
	if _, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000)); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	f.ingestThrough(t, closedAfter(1020))

	if err := f.recover(t); !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("recovery under a live lease = %v, want ErrNothingToRecover", err)
	}
	if got := f.status(t); got != "signing" {
		t.Fatalf("withdrawal is %s, want left to its live worker", got)
	}
}

// Unreachable on XRPL (validated ledgers are final), but a reverted row must still never be adopted.
func TestARevertedTransactionIsNotALanding(t *testing.T) {
	t.Parallel()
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
	// The schema refuses a reverted row that still claims its confirmations.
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

	// Doing nothing or requeueing are both fine; adopting the reverted row is not.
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
