package solanaoutbound

import (
	"context"
	"errors"
	"testing"
)

// accepted signs one transaction and sends it with a clean acceptance from the
// RPC node, which moves the withdrawal to `broadcast`. Acceptance is the node's
// promise to FORWARD the transaction, not the cluster's promise to include it:
// under congestion the blockhash ages out first, and the transaction is then
// dead with the withdrawal still holding every lamport.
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

// spendAttempts leaves the withdrawal with no attempts left. The counter is
// moved by lowering the ceiling rather than by writing the count: migration 8
// refuses an attempt count that changes outside a fenced signing claim.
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

// makeClaimable clears the retry delay a recovery left, so the next claim in
// the same test sees the row instead of a deferred next_attempt_at.
func (f *fixture) makeClaimable(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`,
		f.withdrawalID)
}

// TestADroppedSolanaSendWithNoAttemptsLeftFailsAndReleasesTheHolds.
//
// An accepted send the cluster dropped left the withdrawal in `broadcast`
// forever: settlement needs a confirmed chain transaction, adoption and expiry
// recovery read `signing` only, and Claim reads `queued`. The principal, the fee
// and any rent stayed held against a payment that could no longer happen. Once
// the blockhash has aged out, ingestion has read past it and no chain
// transaction carries the hash, the transaction is provably dead — the same
// proof that frees a `signing` row — and with no attempts left the only honest
// ending is `failed`, holds released.
func TestADroppedSolanaSendWithNoAttemptsLeftFailsAndReleasesTheHolds(t *testing.T) {
	f := newFixture(t)
	f.accepted(t, 100_000, 100_100)
	f.spendAttempts(t)

	if err := f.recover(t, 100_101, 100_101); err != nil {
		t.Fatalf("recover a dropped send with no attempts left: %v", err)
	}
	if got := f.scalar(t, `
		SELECT status || ' ' || failure_code || ' retryable=' || failure_retryable::text
		    || ' hash=' || COALESCE(tx_hash, '-')
		  FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "failed attempts_exhausted retryable=false hash=-" {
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
	// The lifecycle trigger announces the ending; attempt exhaustion is its own
	// event, not an ordinary failure.
	if got := f.scalar(t, `
		SELECT COALESCE(string_agg(event_type, ',' ORDER BY event_type), '<none>')
		  FROM outbox_events
		 WHERE aggregate_type = 'withdrawal' AND aggregate_id = ?::text
		   AND event_type IN ('withdrawal.failed', 'withdrawal.attempts_exhausted')
	`, f.withdrawalID); got != "withdrawal.attempts_exhausted" {
		t.Fatalf("terminal event = %s, want withdrawal.attempts_exhausted", got)
	}
	// Terminal means terminal.
	if err := f.recover(t, 100_101, 100_101); !errors.Is(err, ErrStillLive) {
		t.Fatalf("a failed withdrawal was recovered again: %v", err)
	}
}

// TestADroppedSolanaSendIsNeverFailedWhileItCouldStillLand pins the proof to
// the new row kind. Having no attempts left is not evidence about the chain:
// the blockhash may still be valid, ingestion may not have read the window
// yet, or the transaction may have landed after all.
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
		if err := f.recover(t, 100_101, 100_099); !errors.Is(err, ErrStillLive) {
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
		if err := f.recover(t, 100_101, 100_101); !errors.Is(err, ErrStillLive) {
			t.Fatalf("recovery failed a withdrawal whose transaction landed: %v", err)
		}
		// And the schema agrees on its own: the hash is on the chain.
		err := f.db.Exec(`
			UPDATE withdrawals
			   SET status = 'queued', next_attempt_at = clock_timestamp(),
			       tx_hash = NULL, broadcast_at = NULL, updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'broadcast'`, f.withdrawalID).Error
		assertPostgresRefusal(t, err, "23514", "invalid withdrawal status transition broadcast -> queued")
		// Settlement's, exactly as for any accepted send.
		if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
			t.Fatalf("settle: %v", err)
		}
		if got := f.status(t); got != "confirmed" {
			t.Fatalf("withdrawal is %s, want confirmed", got)
		}
	})
}

// TestADroppedSolanaSendWithAttemptsLeftIsRequeuedOnceProvablyDead.
//
// The proof is the same one that frees a `signing` row, and the ending is the
// one a signing row gets: back to `queued` for a fresh blockhash, holds
// released. Until version 31 the lifecycle trigger admitted broadcast -> queued
// only through the XRPL proof, so the lane parked the row with its holds and
// the customer waited on an operator. Since version 31 the schema admits it
// through solana_signed_send_is_provably_absent, which reads the same evidence
// the lane does: the newest canonical block's height against the window, and
// no chain transaction carrying any of the signed hashes.
func TestADroppedSolanaSendWithAttemptsLeftIsRequeuedOnceProvablyDead(t *testing.T) {
	f := newFixture(t)
	f.accepted(t, 100_000, 100_100)

	// One block short of the window: the lane does not offer the requeue, and
	// the schema would refuse it if something else did.
	if err := f.recover(t, 100_101, 100_099); !errors.Is(err, ErrStillLive) {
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

	// Ingestion has read the last block the transaction could have been in.
	if err := f.recover(t, 100_101, 100_100); err != nil {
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

// TestASolanaSendReorgedOutAfterItsWindowClosedIsRequeued.
//
// A reverted chain transaction is one a reorg dropped. With the window closed
// it can never be included again, so counting it as "on chain" parked the
// withdrawal forever: settlement needs a confirmed transaction, and recovery
// saw the hash and stood down. The Tron lane has said so since its adoption
// path; the Solana proof now agrees, in the lane and in the schema.
func TestASolanaSendReorgedOutAfterItsWindowClosedIsRequeued(t *testing.T) {
	f := newFixture(t)
	prepared := f.accepted(t, 100_000, 100_100)
	f.observeInclusion(t, prepared.TxHash, prepared.FeeLamports)
	// What the reorg walk writes: a reverted row has no inclusion
	// (ck_chain_transactions_inclusion) and, in count mode, zero confirmations
	// (ck_chain_transactions_confirmation_state).
	mustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = 'reverted', reverted_at = clock_timestamp(),
		       inclusion_block_id = NULL, inclusion_position = NULL, inclusion_block_hash = NULL,
		       current_confirmation_count = 0, remaining_confirmation_count = required_confirmation_count,
		       progress_percent = 0, updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND tx_hash = ?`, f.blockchainID, prepared.TxHash)

	if err := f.recover(t, 100_101, 100_100); err != nil {
		t.Fatalf("recover a reorged-out send after its window closed: %v", err)
	}
	if got := f.status(t); got != "queued" {
		t.Fatalf("withdrawal is %s, want queued", got)
	}
	if got := f.activeHolds(t); got != "0" {
		t.Fatalf("active holds = %s after the requeue, want none", got)
	}
}

// TestAnExhaustedQueuedSolanaWithdrawalWithDeadIntentsIsClosed.
//
// The generic reaper closes exhausted `queued` rows only when nothing was ever
// signed; a row whose last episode was recovered back to the queue has a signed
// intent, so the reaper stepped over it and Claim never saw it again. It sat in
// `queued` forever, terminal to nobody.
func TestAnExhaustedQueuedSolanaWithdrawalWithDeadIntentsIsClosed(t *testing.T) {
	f := newFixture(t)
	f.held(t, 100_000, 100_100)
	if err := f.recover(t, 100_101, 100_101); err != nil {
		t.Fatalf("recover the expired signing: %v", err)
	}
	if got := f.status(t); got != "queued" {
		t.Fatalf("withdrawal is %s, want queued", got)
	}
	f.spendAttempts(t)

	if err := f.recover(t, 100_101, 100_101); err != nil {
		t.Fatalf("close the exhausted withdrawal: %v", err)
	}
	if got := f.scalar(t, `
		SELECT status || ' ' || failure_code FROM withdrawals WHERE id = ?
	`, f.withdrawalID); got != "failed attempts_exhausted" {
		t.Fatalf("withdrawal = %q, want failed as attempts_exhausted", got)
	}
}

// TestASolanaRetryIsReleasableAfterARecoveredEpisode.
//
// ReleaseClaim refuses while an intent exists, and rightly: requeueing then
// would sign a second, independently includable transaction. But it counted
// EVERY intent of the withdrawal, including an earlier episode's — one already
// proven dead, which is the only way the row got back to `queued`. A retry
// whose node read failed was then refused, and stranded in `signing` with
// nothing live for recovery to prove dead.
func TestASolanaRetryIsReleasableAfterARecoveredEpisode(t *testing.T) {
	f := newFixture(t)
	f.held(t, 100_000, 100_100)
	if err := f.recover(t, 100_101, 100_101); err != nil {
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

	// And the refusal still holds for THIS claim's own committed signing.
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
