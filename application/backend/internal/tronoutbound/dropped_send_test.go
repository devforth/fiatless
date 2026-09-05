package tronoutbound

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// signAccepted runs the lane up to a send the node ACCEPTED, which moves the
// withdrawal to `broadcast`. Acceptance is a node's promise to forward the
// bytes, not the chain's promise to include them: a transaction can be dropped
// on the way to a block and expire unincluded, with the withdrawal still
// holding its principal and fee.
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

// spendAttempts leaves the withdrawal with no attempts left. The counter is
// moved by lowering the ceiling rather than by writing the count: migration 8
// refuses an attempt count that changes outside a fenced signing claim.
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

// TestADroppedTronSendWithNoAttemptsLeftFailsAndReleasesTheHolds.
//
// An accepted send the network dropped left the withdrawal in `broadcast`
// forever: settlement needs a confirmed chain transaction, adoption and the
// expiry proof read `signing` only, and Claim reads `queued`. Both holds stayed
// active against a payment that could no longer happen. Once the expiration
// has passed with no chain transaction carrying the hash, the transaction is
// provably dead — the same proof that frees a `signing` row — and with no
// attempts left the only honest ending is `failed`, holds released.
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
		SELECT failure_code || ' retryable=' || failure_retryable::text
		    || ' hash=' || COALESCE(tx_hash, '-')
		  FROM withdrawals WHERE id = ?`, fixture.withdrawalID); got != "attempts_exhausted retryable=false hash=-" {
		t.Fatalf("failure = %q, want attempts_exhausted, not retryable, no hash", got)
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
	// The lifecycle trigger announces the ending; attempt exhaustion is its own
	// event, not an ordinary failure.
	if got := fixture.text(t, `
		SELECT COALESCE(string_agg(event_type, ',' ORDER BY event_type), '<none>')
		  FROM outbox_events
		 WHERE aggregate_type = 'withdrawal' AND aggregate_id = ?::text
		   AND event_type IN ('withdrawal.failed', 'withdrawal.attempts_exhausted')
	`, fixture.withdrawalID); got != "withdrawal.attempts_exhausted" {
		t.Fatalf("terminal event = %s, want withdrawal.attempts_exhausted", got)
	}
}

// TestADroppedTronSendIsNeverFailedWhileItCouldStillLand pins the proof to the
// new row kind. Having no attempts left is not evidence about the chain: the
// window may still be open, or the transaction may have landed after all.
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
		// Settlement's, exactly as for any accepted send.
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

// TestADroppedTronSendWithAttemptsLeftIsParkedUntilTheSchemaAdmitsTheRequeue.
//
// The proof is the same, but the ending the lane would choose — back to
// `queued` for a fresh signing — is one the schema refuses: migration 8's
// lifecycle trigger admits broadcast -> queued only when
// xrpl_signed_send_is_provably_absent holds, and a Tron withdrawal has no XRPL
// intent. So the recovery loop must not offer the transition (it would be
// refused on every cycle) and the row stays parked with its holds. This test
// is the pin for the migration that widens that arm with the Tron proof: when
// it lands, the refusal below disappears and this test must be rewritten to
// expect `queued` with the holds released.
func TestADroppedTronSendWithAttemptsLeftIsParkedUntilTheSchemaAdmitsTheRequeue(t *testing.T) {
	fixture := newAdoptionFixture(t)
	prepared := fixture.signAccepted(t, 2*time.Second)
	fixture.waitForExpiry(t, prepared.Expiration)

	if err := fixture.worker(t).RecoverExpired(context.Background()); err != nil {
		t.Fatalf("recovery of a parked broadcast row: %v", err)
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
	if err == nil {
		t.Fatal("the schema admitted broadcast -> queued for a Tron withdrawal; rewrite this test to expect a requeue")
	}
	assertPostgresRefusal(t, err, "23514", "invalid withdrawal status transition broadcast -> queued")
}

// TestAnExhaustedQueuedTronWithdrawalWithDeadIntentsIsClosed.
//
// The generic reaper closes exhausted `queued` rows only when nothing was ever
// signed; a row whose last episode was recovered back to the queue has a signed
// intent, so the reaper stepped over it and Claim never saw it again. It sat in
// `queued` forever, terminal to nobody.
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
