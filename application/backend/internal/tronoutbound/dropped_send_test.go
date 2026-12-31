package tronoutbound

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// Acceptance is the node's promise to forward, not the chain's to include.
func (f adoptionFixture) signAccepted(t *testing.T, window time.Duration) PreparedTransaction {
	t.Helper()
	execution, err := f.store.Claim(
		context.Background(), "tron-worker", f.networks(), 2*time.Minute)
	if err != nil {
		t.Fatalf("claim the Tron withdrawal: %v", err)
	}
	reference := make([]byte, 32)
	for index := range reference {
		reference[index] = byte(index + 1)
	}
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, SigningRequest{
			Reference:       ReferenceBlock{Number: 1, ID: reference},
			ExpirationAfter: window,
			MaximumFeeSun:   big.NewInt(1_100_000),
			ProviderID:      "tron-node",
		})
	if err != nil {
		t.Fatalf("sign the Tron transaction: %v", err)
	}
	outcome, err := f.store.Broadcast(context.Background(), prepared,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendAccepted, "SUCCESS", nil
		})
	if err != nil {
		t.Fatalf("record the accepted broadcast: %v", err)
	}
	if outcome != SendAccepted {
		t.Fatalf("outcome = %s, want accepted", outcome)
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'broadcast'
	`, f.withdrawalID); got != 1 {
		t.Fatal("an accepted send did not move the withdrawal to broadcast")
	}
	return prepared
}

// Lowers the ceiling: the schema refuses an attempt_count change outside a fenced claim.
func (f adoptionFixture) spendAttempts(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE withdrawals SET max_attempts = attempt_count, updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID)
}

func (f adoptionFixture) activeHolds(t *testing.T) int64 {
	t.Helper()
	return f.scalar(t, `
		SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'`, f.withdrawalID)
}

func assertPostgresRefusal(t *testing.T, err error, code, message string) {
	t.Helper()
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) {
		t.Fatalf("error = %T %v, want a postgres refusal", err, err)
	}
	if postgresError.Code != code || !strings.Contains(postgresError.Message, message) {
		t.Fatalf("refused with SQLSTATE %s %q, want %s containing %q",
			postgresError.Code, postgresError.Message, code, message)
	}
}

func TestADroppedTronSendWithNoAttemptsLeftFailsAndReleasesTheHolds(t *testing.T) {
	fixture := newAdoptionFixture(t)
	prepared := fixture.signAccepted(t, 2*time.Second)
	fixture.spendAttempts(t)
	fixture.waitForExpiry(t, prepared.Expiration)

	if err := fixture.worker(t).RecoverExpired(context.Background()); err != nil {
		t.Fatalf("recover a dropped send with no attempts left: %v", err)
	}
	if got, want := fixture.text(t, withdrawalState, fixture.withdrawalID),
		"failed - attempts_exhausted attempts=1 fence=1 lease=none not-ready"; got != want {
		t.Fatalf("withdrawal after recovery = %q, want %q", got, want)
	}
	if got := fixture.text(t, `
		SELECT failure_code || ' hash=' || COALESCE(tx_hash, '-')
		  FROM withdrawals WHERE id = ?`, fixture.withdrawalID); got != "attempts_exhausted hash=-" {
		t.Fatalf("failure = %q, want attempts_exhausted, no hash", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'released'
		   AND release_reason_code = 'attempts_exhausted'`, fixture.withdrawalID); got != 2 {
		t.Fatalf("released holds = %d, want both, as attempts_exhausted", got)
	}
	if got := fixture.activeHolds(t); got != 0 {
		t.Fatalf("active holds = %d after a terminal recovery, want none", got)
	}
	if got := fixture.text(t, `
		SELECT COALESCE(string_agg(event_type || '/' || (payload->'failure'->>'code'), ',' ORDER BY event_type), '<none>')
		  FROM outbox_events
		 WHERE aggregate_type = 'withdrawal' AND aggregate_id = ?::text AND event_type = 'payout.failed'
	`, fixture.withdrawalID); got != "payout.failed/attempts_exhausted" {
		t.Fatalf("terminal event = %s, want payout.failed/attempts_exhausted", got)
	}
}

// Having no attempts left is not evidence about the chain.
func TestADroppedTronSendIsNeverFailedWhileItCouldStillLand(t *testing.T) {
	t.Run("the window is still open", func(t *testing.T) {
		fixture := newAdoptionFixture(t)
		fixture.signAccepted(t, time.Minute)
		fixture.spendAttempts(t)
		if err := fixture.worker(t).RecoverExpired(context.Background()); err != nil {
			t.Fatalf("recovery inside the window: %v", err)
		}
		if got := fixture.scalar(t, `
			SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'broadcast'
		`, fixture.withdrawalID); got != 1 {
			t.Fatalf("withdrawal = %q, want still broadcast",
				fixture.text(t, withdrawalState, fixture.withdrawalID))
		}
		if got := fixture.activeHolds(t); got != 2 {
			t.Fatalf("active holds = %d, want both kept", got)
		}
	})
	t.Run("the transaction landed", func(t *testing.T) {
		fixture := newAdoptionFixture(t)
		prepared := fixture.signAccepted(t, 2*time.Second)
		fixture.spendAttempts(t)
		fixture.observeInclusion(t, prepared.TxHash, 420_000)
		fixture.waitForExpiry(t, prepared.Expiration)
		if err := fixture.worker(t).RecoverExpired(context.Background()); err != nil {
			t.Fatalf("recovery of a landed transaction: %v", err)
		}
		if got := fixture.scalar(t, `
			SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'broadcast'
		`, fixture.withdrawalID); got != 1 {
			t.Fatalf("withdrawal = %q, want left for settlement",
				fixture.text(t, withdrawalState, fixture.withdrawalID))
		}
		err := fixture.db.Exec(`
			UPDATE withdrawals
			   SET status = 'queued', next_attempt_at = clock_timestamp(),
			       tx_hash = NULL, broadcast_at = NULL, updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'broadcast'`, fixture.withdrawalID).Error
		assertPostgresRefusal(t, err, "23514", "invalid withdrawal status transition broadcast -> queued")
		if err := fixture.store.SettleNext(context.Background(), "settler-1"); err != nil {
			t.Fatalf("settle: %v", err)
		}
		if got := fixture.scalar(t, `
			SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'confirmed'
		`, fixture.withdrawalID); got != 1 {
			t.Fatal("the landed transaction did not settle")
		}
	})
}

// The proof reads the chain's clock (the newest ingested block), not the wall clock.
func TestADroppedTronSendWithAttemptsLeftIsRequeuedOnceProvablyDead(t *testing.T) {
	fixture := newAdoptionFixture(t)
	prepared := fixture.signAccepted(t, 2*time.Second)

	// Wall clock past the expiration, but no ingested block is: the lane holds and the schema refuses.
	fixture.waitForClock(t, prepared.Expiration)
	if err := fixture.worker(t).RecoverExpired(context.Background()); err != nil {
		t.Fatalf("recovery behind the scanner: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'broadcast'
	`, fixture.withdrawalID); got != 1 {
		t.Fatalf("withdrawal = %q, want parked in broadcast",
			fixture.text(t, withdrawalState, fixture.withdrawalID))
	}
	if got := fixture.activeHolds(t); got != 2 {
		t.Fatalf("active holds = %d, want both kept while the row is parked", got)
	}
	err := fixture.db.Exec(`
		UPDATE withdrawals
		   SET status = 'queued', next_attempt_at = clock_timestamp(),
		       tx_hash = NULL, broadcast_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'broadcast'`, fixture.withdrawalID).Error
	assertPostgresRefusal(t, err, "23514", "invalid withdrawal status transition broadcast -> queued")

	// A block stamped exactly at the expiration is not past it: the next block may still carry it.
	fixture.ingestBlockAt(t, prepared.Expiration)
	fixture.buryChain(t, chaintron.AbsenceProofDepth)
	if err := fixture.worker(t).RecoverExpired(context.Background()); err != nil {
		t.Fatalf("recovery at the expiration boundary: %v", err)
	}
	if got := fixture.activeHolds(t); got != 2 {
		t.Fatalf("active holds = %d at the boundary, want both kept", got)
	}
	err = fixture.db.Exec(`
		UPDATE withdrawals
		   SET status = 'queued', next_attempt_at = clock_timestamp(),
		       tx_hash = NULL, broadcast_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'broadcast'`, fixture.withdrawalID).Error
	assertPostgresRefusal(t, err, "23514", "invalid withdrawal status transition broadcast -> queued")

	// The scanner commits a block past the expiration without the hash.
	fixture.ingestPastExpiry(t)
	if err := fixture.worker(t).RecoverExpired(context.Background()); err != nil {
		t.Fatalf("recover a dropped send once its absence was provable: %v", err)
	}
	if got, want := fixture.text(t, withdrawalState, fixture.withdrawalID),
		"queued - expired_without_inclusion attempts=1 fence=1 lease=none ready"; got != want {
		t.Fatalf("withdrawal after recovery = %q, want %q", got, want)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'released'
		   AND release_reason_code = 'expired_without_inclusion'`, fixture.withdrawalID); got != 2 {
		t.Fatalf("released holds = %d, want both as expired_without_inclusion", got)
	}
	if got := fixture.activeHolds(t); got != 0 {
		t.Fatalf("active holds = %d after the requeue, want none", got)
	}
}

// The proof is about the send one claim signed: holds another claim took are not its to give back.
func TestADeadTronSendGivesBackOnlyItsOwnClaimsHolds(t *testing.T) {
	fixture := newAdoptionFixture(t)
	prepared := fixture.signAccepted(t, 2*time.Second)
	testutil.WithTriggersDisabled(t, fixture.db, "withdrawal_reservations", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE withdrawal_reservations SET withdrawal_fencing_token = withdrawal_fencing_token + 1
			WHERE withdrawal_id = ?`, fixture.withdrawalID)
	})
	fixture.waitForExpiry(t, prepared.Expiration)
	if err := fixture.worker(t).RecoverExpired(context.Background()); !errors.Is(err, ErrStateConflict) {
		t.Fatalf("recovery over another claim's holds = %v, want %v", err, ErrStateConflict)
	}
	if got := fixture.activeHolds(t); got != 2 {
		t.Fatalf("active holds = %d, want both of the other claim's kept", got)
	}
}

func TestATronSendReorgedOutAfterItsWindowClosedIsRequeued(t *testing.T) {
	fixture := newAdoptionFixture(t)
	prepared := fixture.signAccepted(t, 2*time.Second)
	fixture.observeInclusion(t, prepared.TxHash, 420_000)
	mustExec(t, fixture.db, `
		UPDATE chain_transactions
		   SET state = 'reverted', reverted_at = clock_timestamp(),
		       inclusion_block_id = NULL, inclusion_position = NULL, inclusion_block_hash = NULL,
		       current_confirmation_count = 0, remaining_confirmation_count = required_confirmation_count,
		       progress_percent = 0, updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND tx_hash = ?`, fixture.blockchainID, prepared.TxHash)
	fixture.waitForExpiry(t, prepared.Expiration)

	if err := fixture.worker(t).RecoverExpired(context.Background()); err != nil {
		t.Fatalf("recover a reorged-out send after its window closed: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'queued'
	`, fixture.withdrawalID); got != 1 {
		t.Fatalf("withdrawal = %q, want queued", fixture.text(t, withdrawalState, fixture.withdrawalID))
	}
	if got := fixture.activeHolds(t); got != 0 {
		t.Fatalf("active holds = %d after the requeue, want none", got)
	}
}

// The generic reaper skips a queued row with a signed intent, so this lane must close it.
func TestAnExhaustedQueuedTronWithdrawalWithDeadIntentsIsClosed(t *testing.T) {
	fixture := newAdoptionFixture(t)
	prepared := fixture.signAmbiguously(t, 2*time.Second)
	fixture.waitForExpiry(t, prepared.Expiration)
	if err := fixture.worker(t).RecoverExpired(context.Background()); err != nil {
		t.Fatalf("recover the expired signing: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'queued'
	`, fixture.withdrawalID); got != 1 {
		t.Fatalf("withdrawal = %q, want queued", fixture.text(t, withdrawalState, fixture.withdrawalID))
	}
	fixture.spendAttempts(t)

	if err := fixture.worker(t).RecoverExpired(context.Background()); err != nil {
		t.Fatalf("close the exhausted withdrawal: %v", err)
	}
	if got, want := fixture.text(t, withdrawalState, fixture.withdrawalID),
		"failed - attempts_exhausted attempts=1 fence=1 lease=none not-ready"; got != want {
		t.Fatalf("withdrawal after closing = %q, want %q", got, want)
	}
}

// A person's transfer paid it while its last send expired: the lane leaves it to that person, its merchant would pay
// a failed one again.
func TestAnExhaustedTronPayoutATransferPaidIsNotEndedByItsLane(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	prepared := f.signAmbiguously(t, 2*time.Second)
	f.waitForExpiry(t, prepared.Expiration)
	f.recoverAsRuntime(t)
	f.spendAttempts(t)
	paying := testutil.RecordPaymentByHand(t, f.db, f.withdrawalID, strings.Repeat("ab", 32), 1000, 1_100_000, 0)
	testutil.TreasuryWallet(t, f.db, f.blockchainID)
	testutil.NameOutflow(t, f.db, f.withdrawalID, paying)
	f.recoverAsRuntime(t)
	if got := f.text(t, `SELECT status || ' held=' || payout_repeats_outflow(id) FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "queued held=true" {
		t.Fatalf("the payout is %q, want it queued for a person", got)
	}
}
