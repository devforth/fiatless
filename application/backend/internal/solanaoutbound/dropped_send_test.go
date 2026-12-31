package solanaoutbound

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Acceptance is the node's promise to forward, not the cluster's to include.
func (f *fixture) accepted(t *testing.T, height, lastValid uint64) PreparedTransaction {
	t.Helper()
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(height, lastValid))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendAccepted, "sig", nil
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	if got := f.status(t); got != "broadcast" {
		t.Fatalf("withdrawal is %s after an accepted send, want broadcast", got)
	}
	return prepared
}

// Lowers the ceiling: the schema refuses an attempt_count change outside a fenced claim.
func (f *fixture) spendAttempts(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE withdrawals SET max_attempts = attempt_count, updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID)
}

func (f *fixture) activeHolds(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'`, f.withdrawalID)
}

func (f *fixture) makeClaimable(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`,
		f.withdrawalID)
}

// A transfer may have paid it: its attempts spent and its send expired, it stays queued for a person's word.
func TestAnExhaustedSolanaPayoutATransferPaidIsNotEndedByItsLane(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.accepted(t, 100_000, 100_100)
	f.spendAttempts(t)
	paying := testutil.RecordPaymentByHand(t, f.db, f.withdrawalID, strings.Repeat("5", 87), 900, 5000, 0)
	testutil.TreasuryWallet(t, f.db, f.blockchainID)
	testutil.NameOutflow(t, f.db, f.withdrawalID, paying)
	if err := f.recover(t, pastExpiry, pastExpiry); err != nil {
		t.Fatal(err)
	}
	if got := f.scalar(t, `SELECT status || ' held=' || payout_repeats_outflow(id) FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "queued held=true" {
		t.Fatalf("the payout is %q, want it queued for a person", got)
	}
}

func TestADroppedSolanaSendWithNoAttemptsLeftFailsAndReleasesTheHolds(t *testing.T) {
	f := newFixture(t)
	f.accepted(t, 100_000, 100_100)
	f.spendAttempts(t)

	if err := f.recover(t, pastExpiry, pastExpiry); err != nil {
		t.Fatalf("recover a dropped send with no attempts left: %v", err)
	}
	if got := f.scalar(t, `
		SELECT status || ' ' || failure_code || ' hash=' || COALESCE(tx_hash, '-')
		  FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "failed attempts_exhausted hash=-" {
		t.Fatalf("withdrawal after recovery = %q, want failed as attempts_exhausted with no hash", got)
	}
	if got := f.scalar(t, `
		SELECT COALESCE(string_agg(purpose, ',' ORDER BY purpose), '<none>')
		  FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'released'
		   AND release_reason_code = 'attempts_exhausted'`, f.withdrawalID); got != "network_fee,principal" {
		t.Fatalf("released holds = %s, want both, as attempts_exhausted", got)
	}
	if got := f.activeHolds(t); got != "0" {
		t.Fatalf("active holds = %s after a terminal recovery, want none", got)
	}
	if got := f.scalar(t, `
		SELECT COALESCE(string_agg(event_type || '/' || (payload->'failure'->>'code'), ',' ORDER BY event_type), '<none>')
		  FROM outbox_events
		 WHERE aggregate_type = 'withdrawal' AND aggregate_id = ?::text AND event_type = 'payout.failed'
	`, f.withdrawalID); got != "payout.failed/attempts_exhausted" {
		t.Fatalf("terminal event = %s, want payout.failed/attempts_exhausted", got)
	}
	if err := f.recover(t, pastExpiry, pastExpiry); !errors.Is(err, ErrStillLive) {
		t.Fatalf("a failed withdrawal was recovered again: %v", err)
	}
}

// While a recovery is open a dropped last send waits queued, holding nothing, and fails once the recovery is accepted.
func TestADroppedSolanaSendWithNoAttemptsLeftWaitsForAnOpenRecovery(t *testing.T) {
	f := newFixture(t)
	f.accepted(t, 100_000, 100_100)
	f.spendAttempts(t)
	accept := testutil.OpenRecoveryHold(t, f.db)
	if err := f.recover(t, pastExpiry, pastExpiry); err != nil {
		t.Fatalf("recover the dropped last send during the recovery: %v", err)
	}
	if got := f.status(t) + " holds=" + f.activeHolds(t); got != "queued holds=0" {
		t.Fatalf("during the recovery the dropped last send is %s, want queued holds=0", got)
	}
	if err := f.recover(t, pastExpiry, pastExpiry); !errors.Is(err, ErrStillLive) {
		t.Fatalf("a second recovery pass during the recovery = %v, want ErrStillLive", err)
	}
	accept()
	if err := f.recover(t, pastExpiry, pastExpiry); err != nil {
		t.Fatalf("recover the dropped last send once the recovery is accepted: %v", err)
	}
	if got := f.scalar(t, `SELECT status || ' ' || failure_code FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "failed attempts_exhausted" {
		t.Fatalf("after the accept the payout is %s, want failed attempts_exhausted", got)
	}
}

// Having no attempts left is not evidence about the chain.
func TestADroppedSolanaSendIsNeverFailedWhileItCouldStillLand(t *testing.T) {
	t.Run("the blockhash is still valid", func(t *testing.T) {
		f := newFixture(t)
		f.accepted(t, 100_000, 100_100)
		f.spendAttempts(t)
		if err := f.recover(t, 100_050, 100_050); !errors.Is(err, ErrStillLive) {
			t.Fatalf("recovery acted inside the window: %v", err)
		}
		if got := f.status(t); got != "broadcast" {
			t.Fatalf("withdrawal is %s, want still broadcast", got)
		}
		if got := f.activeHolds(t); got != "2" {
			t.Fatalf("active holds = %s, want both kept", got)
		}
	})
	t.Run("ingestion has not read the window", func(t *testing.T) {
		f := newFixture(t)
		f.accepted(t, 100_000, 100_100)
		f.spendAttempts(t)
		if err := f.recover(t, pastExpiry, pastExpiry-1); !errors.Is(err, ErrStillLive) {
			t.Fatalf("recovery trusted a lagging scanner's silence: %v", err)
		}
		if got := f.status(t); got != "broadcast" {
			t.Fatalf("withdrawal is %s, want still broadcast", got)
		}
	})
	t.Run("the transaction landed", func(t *testing.T) {
		f := newFixture(t)
		prepared := f.accepted(t, 100_000, 100_100)
		f.spendAttempts(t)
		f.observeInclusion(t, prepared.TxHash, prepared.FeeLamports)
		if err := f.recover(t, pastExpiry, pastExpiry); !errors.Is(err, ErrStillLive) {
			t.Fatalf("recovery failed a withdrawal whose transaction landed: %v", err)
		}
		err := f.db.Exec(`
			UPDATE withdrawals
			   SET status = 'queued', next_attempt_at = clock_timestamp(),
			       tx_hash = NULL, broadcast_at = NULL, updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'broadcast'`, f.withdrawalID).Error
		assertPostgresRefusal(t, err, "23514", "invalid withdrawal status transition broadcast -> queued")
		if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
			t.Fatalf("settle: %v", err)
		}
		if got := f.status(t); got != "confirmed" {
			t.Fatalf("withdrawal is %s, want confirmed", got)
		}
	})
}

func TestADroppedSolanaSendWithAttemptsLeftIsRequeuedOnceProvablyDead(t *testing.T) {
	f := newFixture(t)
	f.accepted(t, 100_000, 100_100)

	// One block short: the lane holds, and the schema refuses a manual requeue.
	if err := f.recover(t, pastExpiry, pastExpiry-1); !errors.Is(err, ErrStillLive) {
		t.Fatalf("recovery one block short of the horizon = %v, want ErrStillLive", err)
	}
	if got := f.status(t); got != "broadcast" {
		t.Fatalf("withdrawal is %s, want parked in broadcast", got)
	}
	if got := f.activeHolds(t); got != "2" {
		t.Fatalf("active holds = %s, want both kept while the row is parked", got)
	}
	err := f.db.Exec(`
		UPDATE withdrawals
		   SET status = 'queued', next_attempt_at = clock_timestamp(),
		       tx_hash = NULL, broadcast_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'broadcast'`, f.withdrawalID).Error
	assertPostgresRefusal(t, err, "23514", "invalid withdrawal status transition broadcast -> queued")

	// Ingestion has read the last block the transaction could have been in: one past lastValidBlockHeight.
	if err := f.recover(t, pastExpiry, pastExpiry); err != nil {
		t.Fatalf("recover a dropped send once its absence was provable: %v", err)
	}
	if got := f.scalar(t, `
		SELECT status || ' hash=' || COALESCE(tx_hash, '-') || ' error=' || COALESCE(last_error, '-')
		  FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "queued hash=- error=blockhash_expired_without_inclusion" {
		t.Fatalf("withdrawal after recovery = %q, want requeued without a hash", got)
	}
	if got := f.scalar(t, `
		SELECT COALESCE(string_agg(purpose, ',' ORDER BY purpose), '<none>')
		  FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'released'
		   AND release_reason_code = 'blockhash_expired_without_inclusion'`, f.withdrawalID); got != "network_fee,principal" {
		t.Fatalf("released holds = %s, want both", got)
	}
	if got := f.activeHolds(t); got != "0" {
		t.Fatalf("active holds = %s after the requeue, want none", got)
	}
}

func TestASolanaSendReorgedOutAfterItsWindowClosedIsRequeued(t *testing.T) {
	f := newFixture(t)
	prepared := f.accepted(t, 100_000, 100_100)
	f.observeInclusion(t, prepared.TxHash, prepared.FeeLamports)
	// Mirrors the reorg walk's write; the inclusion and confirmation CHECKs require these columns.
	mustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = 'reverted', reverted_at = clock_timestamp(),
		       inclusion_block_id = NULL, inclusion_position = NULL, inclusion_block_hash = NULL,
		       current_confirmation_count = 0, remaining_confirmation_count = required_confirmation_count,
		       progress_percent = 0, updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND tx_hash = ?`, f.blockchainID, prepared.TxHash)

	if err := f.recover(t, pastExpiry, pastExpiry); err != nil {
		t.Fatalf("recover a reorged-out send after its window closed: %v", err)
	}
	if got := f.status(t); got != "queued" {
		t.Fatalf("withdrawal is %s, want queued", got)
	}
	if got := f.activeHolds(t); got != "0" {
		t.Fatalf("active holds = %s after the requeue, want none", got)
	}
}

// The generic reaper skips a queued row with a signed intent, so this lane must close it.
func TestAnExhaustedQueuedSolanaWithdrawalWithDeadIntentsIsClosed(t *testing.T) {
	f := newFixture(t)
	f.held(t, 100_000, 100_100)
	if err := f.recover(t, pastExpiry, pastExpiry); err != nil {
		t.Fatalf("recover the expired signing: %v", err)
	}
	if got := f.status(t); got != "queued" {
		t.Fatalf("withdrawal is %s, want queued", got)
	}
	f.spendAttempts(t)

	if err := f.recover(t, pastExpiry, pastExpiry); err != nil {
		t.Fatalf("close the exhausted withdrawal: %v", err)
	}
	if got := f.scalar(t, `
		SELECT status || ' ' || failure_code FROM withdrawals WHERE id = ?
	`, f.withdrawalID); got != "failed attempts_exhausted" {
		t.Fatalf("withdrawal = %q, want failed as attempts_exhausted", got)
	}
}

// Only this claim's intent blocks ReleaseClaim; an earlier episode's is already proven dead.
func TestASolanaRetryIsReleasableAfterARecoveredEpisode(t *testing.T) {
	f := newFixture(t)
	f.held(t, 100_000, 100_100)
	if err := f.recover(t, pastExpiry, pastExpiry); err != nil {
		t.Fatalf("recover the first episode: %v", err)
	}
	f.makeClaimable(t)
	retry := f.claim(t)
	if retry.Lease.FencingToken != 2 {
		t.Fatalf("retry fence = %d, want 2", retry.Lease.FencingToken)
	}

	if err := f.store.ReleaseClaim(
		context.Background(), retry.Lease, 0, "blockhash_unavailable"); err != nil {
		t.Fatalf("release of the retry = %v; the first episode's dead intent must not strand it", err)
	}
	if got := f.scalar(t, `
		SELECT status || ' ' || last_error || ' fence=' || lease_fencing_token
		  FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "queued blockhash_unavailable fence=2" {
		t.Fatalf("withdrawal after the release = %q", got)
	}

	f.makeClaimable(t)
	third := f.claim(t)
	if _, err := f.store.PrepareSignedTransaction(
		context.Background(), third.Lease, f.signer, f.request(100_200, 100_300)); err != nil {
		t.Fatalf("prepare the third episode: %v", err)
	}
	if err := f.store.ReleaseClaim(
		context.Background(), third.Lease, 0, "signing_failed"); !errors.Is(err, ErrStillLive) {
		t.Fatalf("release with this claim's intent committed = %v, want ErrStillLive", err)
	}
}
