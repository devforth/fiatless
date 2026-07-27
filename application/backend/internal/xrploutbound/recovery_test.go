package xrploutbound

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// ingestThrough advances the canonical checkpoint as if the lane had scanned
// every ledger up to and including position. next_position is the NEXT unit of
// work, so ingested-through is one below it.
func (f *fixture) ingestThrough(t *testing.T, position int64) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE chain_sync_checkpoints
		   SET next_position = ?, version = version + 1, updated_at = now()
		 WHERE blockchain_id = ? AND stream = 'live:xrpl:canonical:v1'`,
		position+1, f.blockchainID)
}

// park signs one transaction and submits it with no answer from the node.
func (f *fixture) park(t *testing.T) PreparedTransaction {
	t.Helper()
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	outcome, err := f.store.Broadcast(context.Background(), prepared, time.Second,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendAmbiguous, "", errors.New("terRETRY")
		})
	if err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	if outcome != SendAmbiguous {
		t.Fatalf("outcome = %s, want ambiguous", outcome)
	}
	return prepared
}

func assertPostgresRefusal(t *testing.T, err error, wantCode, wantFragment string) {
	t.Helper()
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) {
		t.Fatalf("error = %T %v, want a PostgreSQL refusal", err, err)
	}
	if postgresError.Code != wantCode {
		t.Fatalf("SQLSTATE = %s (%s), want %s",
			postgresError.Code, postgresError.Message, wantCode)
	}
	if !strings.Contains(postgresError.Message, wantFragment) {
		t.Fatalf("refused with %q, want a message containing %q",
			postgresError.Message, wantFragment)
	}
}

// TestAnAmbiguousSendParksInsteadOfRequeueing.
//
// A submit with no answer may already be in rippled's queue and can still
// validate at any ledger up to its LastLedgerSequence. Requeueing would re-sign
// at a NEW account sequence — a second independently includable transaction for
// one obligation, and the customer is paid twice.
func TestAnAmbiguousSendParksInsteadOfRequeueing(t *testing.T) {
	f := newFixture(t)
	f.park(t)

	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast" {
		t.Fatalf("withdrawal is %s after an unanswered submit, want parked in broadcast", got)
	}
	// Nothing may sign it again while the window is open: the claim finds no
	// work, and recovery has no proof to act on.
	if _, err := f.store.Claim(context.Background(), "worker-2",
		[]uuid.UUID{f.blockchainID}, 5*time.Minute); !errors.Is(err, ErrNoWork) {
		t.Fatalf("claim of a parked withdrawal = %v, want ErrNoWork", err)
	}
	if err := f.store.RecoverParked(context.Background(), "worker-1",
		[]uuid.UUID{f.blockchainID}, time.Second); !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("recovery of an open window = %v, want ErrNothingToRecover", err)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM xrpl_transaction_intents WHERE withdrawal_id = ?
	`, f.withdrawalID); got != "1" {
		t.Fatalf("xrpl intents = %s while the first window is open, want 1", got)
	}
}

// TestAParkedSendSettlesWhenItLands is why the park is in `broadcast` and not
// somewhere private to this lane: settlement already claims `broadcast` rows by
// the intent's hash, so an ambiguous submit that did reach the chain needs no
// recovery step at all.
func TestAParkedSendSettlesWhenItLands(t *testing.T) {
	f := newFixture(t)
	prepared := f.park(t)
	f.observeInclusion(t, prepared.TxHash, prepared.FeeDrops)

	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle a parked withdrawal that landed: %v", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "confirmed" {
		t.Fatalf("withdrawal is %s, want confirmed", got)
	}
}

// TestRecoveryNeedsIngestionPastTheWindowAndAnAbsentHash.
//
// Window closure proves only that no NEW inclusion can occur. The hash is what
// proves the transaction did not already land, and the ingested ledger index is
// what makes its absence evidence rather than silence.
func TestRecoveryNeedsIngestionPastTheWindowAndAnAbsentHash(t *testing.T) {
	t.Run("the chain is not ingested past the window", func(t *testing.T) {
		f := newFixture(t)
		f.park(t)
		// One short of the intent's LastLedgerSequence of 1020.
		f.ingestThrough(t, 1019)
		if err := f.store.RecoverParked(context.Background(), "worker-1",
			[]uuid.UUID{f.blockchainID}, time.Second); !errors.Is(err, ErrNothingToRecover) {
			t.Fatalf("recovery one ledger short of the window = %v, want ErrNothingToRecover", err)
		}
		if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
			f.withdrawalID); got != "broadcast" {
			t.Fatalf("withdrawal is %s, want still parked", got)
		}
	})

	t.Run("the transaction is on chain", func(t *testing.T) {
		f := newFixture(t)
		prepared := f.park(t)
		f.observeInclusion(t, prepared.TxHash, prepared.FeeDrops)
		f.ingestThrough(t, 1020)
		if err := f.store.RecoverParked(context.Background(), "worker-1",
			[]uuid.UUID{f.blockchainID}, time.Second); !errors.Is(err, ErrNothingToRecover) {
			t.Fatalf("recovery of a landed transaction = %v, want ErrNothingToRecover", err)
		}
		if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
			f.withdrawalID); got != "broadcast" {
			t.Fatalf("withdrawal is %s after its transaction landed, want still parked", got)
		}
	})

	t.Run("ingested past the window with no hash on chain", func(t *testing.T) {
		f := newFixture(t)
		f.park(t)
		f.ingestThrough(t, 1020)
		// No retry delay: the re-sign below is claimed in the same test, and a
		// deferred next_attempt_at would make the claim look like no work.
		if err := f.store.RecoverParked(context.Background(), "worker-1",
			[]uuid.UUID{f.blockchainID}, 0); err != nil {
			t.Fatalf("recovery of a provably unsent transaction: %v", err)
		}
		if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
			f.withdrawalID); got != "queued" {
			t.Fatalf("withdrawal is %s, want requeued", got)
		}
		if got := f.scalar(t, `
			SELECT coalesce(tx_hash, '') FROM withdrawals WHERE id = ?
		`, f.withdrawalID); got != "" {
			t.Fatalf("requeued withdrawal still advertises tx_hash %q", got)
		}
		if got := f.scalar(t, `
			SELECT count(*)::text FROM withdrawal_reservations
			 WHERE withdrawal_id = ? AND status = 'active'
		`, f.withdrawalID); got != "0" {
			t.Fatalf("active holds = %s after recovery, want none", got)
		}
		// And the re-sign the recovery exists to enable is admitted: a new
		// sequence, past the old window, with nothing carrying the old hash.
		retry := f.claim(t)
		if _, err := f.store.PrepareSignedTransaction(
			context.Background(), retry.Lease, f.signer, f.request(8, 1021)); err != nil {
			t.Fatalf("re-signing after a proven non-send must be allowed: %v", err)
		}
	})
}

// TestTheDatabaseRefusesAnUnprovenUnpark. The recovery query chooses which row
// to offer; the schema decides whether it may move. A worker that skipped the
// proof — or an operator with a psql prompt — gets the same refusal.
func TestTheDatabaseRefusesAnUnprovenUnpark(t *testing.T) {
	f := newFixture(t)
	f.park(t)
	err := f.db.Exec(`
		UPDATE withdrawals
		   SET status = 'queued', next_attempt_at = clock_timestamp(),
		       tx_hash = NULL, broadcast_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'broadcast'`, f.withdrawalID).Error
	if err == nil {
		t.Fatal("a parked withdrawal was requeued with nothing proving it unsent")
	}
	assertPostgresRefusal(t, err, "23514",
		"invalid withdrawal status transition broadcast -> queued")
}

// TestASecondSequenceIsRefusedWhileTheFirstIsOnChain is migration 44's
// single-send rule, second half.
//
// A rejected submit requeues, which is safe as long as nothing was included. If
// something WAS — the node's rejection was about a later duplicate, or the
// sequence was consumed elsewhere — then the account reports a different
// sequence and the retry necessarily carries one. The closed window says nothing
// about that; only the hash does.
func TestASecondSequenceIsRefusedWhileTheFirstIsOnChain(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, 0,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendRejected, "", errors.New("tefPAST_SEQ")
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	f.observeInclusion(t, prepared.TxHash, prepared.FeeDrops)

	// Ledger 1021 is past the first intent's window, which closed at 1020, so
	// window closure alone would admit this signing.
	retry := f.claim(t)
	_, err = f.store.PrepareSignedTransaction(
		context.Background(), retry.Lease, f.signer, f.request(8, 1021))
	if err == nil {
		t.Fatal("a second sequence was accepted while the first transaction is on chain")
	}
	assertPostgresRefusal(t, err, "55000", "is on chain")
	if got := f.scalar(t, `
		SELECT count(*)::text FROM xrpl_transaction_intents WHERE withdrawal_id = ?
	`, f.withdrawalID); got != "1" {
		t.Fatalf("xrpl intents = %s, want only the one that landed", got)
	}
}
