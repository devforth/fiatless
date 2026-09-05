package bitcoinoutbound

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// acceptedSend takes the withdrawal to a send the node accepted, which moves it
// to `broadcast`. Acceptance is the node's promise to relay, not the chain's
// promise to mine: a transaction can be evicted from every mempool — expiry, a
// full mempool at a low fee rate — and never confirm, while the withdrawal
// still holds both ledger holds and the coins.
func (f *outboundFixture) acceptedSend(t *testing.T) PreparedTransaction {
	t.Helper()
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, 0,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendAccepted, "node-1", nil
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast" {
		t.Fatalf("withdrawal is %s after an accepted send, want broadcast", got)
	}
	return prepared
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

// TestAnAcceptedBitcoinSendThatNeverLandsIsFencedOnceAttemptsRunOut.
//
// A signed Bitcoin transaction never expires, so an accepted send that never
// confirms has no proof of absence to release anything on: the bytes stay
// valid for as long as the coins are unspent. With no attempts left the only
// honest ending is the operator case the lane already opens for exhausted
// rows, and it must open it for a `broadcast` row too — the holds and the
// coins stay exactly where they are.
func TestAnAcceptedBitcoinSendThatNeverLandsIsFencedOnceAttemptsRunOut(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	f.acceptedSend(t)
	mustExec(t, f.db, `
		UPDATE withdrawals SET max_attempts = attempt_count, updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID)

	if err := f.worker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}).
		ProcessNext(context.Background()); err != nil {
		t.Fatalf("idle cycle: %v", err)
	}
	if got := f.scalar(t, `
		SELECT status || ' ' || attention_reason_code
		  FROM outbound_reconciliation_cases WHERE withdrawal_id = ?
	`, f.withdrawalID); got != "operator_attention "+codeSignedAttemptsExhausted {
		t.Fatalf("case = %q, want operator_attention as %s", got, codeSignedAttemptsExhausted)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast" {
		t.Fatalf("withdrawal is %s; fencing must not decide its outcome", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'`, f.withdrawalID); got != "2" {
		t.Fatalf("%s active ledger holds after fencing, want the original 2", got)
	}
	if got := f.scalar(t, `
		SELECT status FROM bitcoin_utxos WHERE blockchain_id = ?`, f.blockchainID); got != "reserved" {
		t.Fatalf("the coin is %q after fencing; a signed transaction never expires", got)
	}
}

// TestAnAcceptedBitcoinSendThatNeverLandsCannotBeRequeuedUntilTheSchemaAdmitsIt.
//
// With attempts left, the Bitcoin-correct recovery of an evicted send is a
// requeue: the retry re-signs the SAME coins at a higher fee rate, and the
// chain lets at most one of the two confirm, which is exactly why a rejected
// or unanswered send requeues from `signing` today with no proof at all. The
// proof an evicted `broadcast` row needs is therefore not one of absence but of
// eviction — the node no longer holds the txid in its mempool (getmempoolentry
// answers "not in mempool"), every reserved outpoint is still unspent
// (gettxout), no chain transaction carries any of the withdrawal's intent
// txids, and the coin reservation is still active — and the transition it
// needs is broadcast -> queued, which migration 8's lifecycle trigger admits
// only on the XRPL absence proof. Until a migration widens that arm for a
// Bitcoin withdrawal whose coins are still reserved to it and whose intents are
// all absent from the ingested chain, every loop steps over the row and it
// stays parked, holds and coins intact. This test is that pin.
func TestAnAcceptedBitcoinSendThatNeverLandsCannotBeRequeuedUntilTheSchemaAdmitsIt(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	f.acceptedSend(t)
	networks := []uuid.UUID{f.blockchainID}
	ctx := context.Background()

	if _, err := f.store.Claim(ctx, "worker-2", networks, 5*time.Minute); !errors.Is(err, ErrNoWork) {
		t.Fatalf("claim of a broadcast row = %v, want ErrNoWork", err)
	}
	if _, err := f.store.RecoverStrandedSend(ctx, networks, 0,
		func(context.Context, []byte) (SendOutcome, string, error) {
			t.Error("a broadcast row was re-sent as a stranded send")
			return SendAccepted, "", nil
		}); !errors.Is(err, ErrNoWork) {
		t.Fatalf("stranded-send recovery = %v, want ErrNoWork", err)
	}
	if _, err := f.store.AdoptLandedTransaction(ctx, networks); !errors.Is(err, ErrNothingLanded) {
		t.Fatalf("adoption = %v, want ErrNothingLanded", err)
	}
	if _, err := f.store.ParkUnresolvableSigning(ctx, networks, "worker-1"); !errors.Is(err, ErrNothingToPark) {
		t.Fatalf("fencing = %v, want ErrNothingToPark while attempts remain", err)
	}
	if err := f.store.SettleNext(ctx, "settler-1"); !errors.Is(err, ErrNothingToSettle) {
		t.Fatalf("settlement = %v, want ErrNothingToSettle", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast" {
		t.Fatalf("withdrawal is %s, want parked in broadcast", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'`, f.withdrawalID); got != "2" {
		t.Fatalf("%s active ledger holds, want both kept while the row is parked", got)
	}

	// The requeue a fee bump needs, and the exact refusal it meets.
	err := f.db.Exec(`
		UPDATE withdrawals
		   SET status = 'queued', next_attempt_at = clock_timestamp(),
		       tx_hash = NULL, broadcast_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'broadcast'`, f.withdrawalID).Error
	if err == nil {
		t.Fatal("the schema admitted broadcast -> queued for a Bitcoin withdrawal; rewrite this test to expect a fee-bump requeue")
	}
	assertPostgresRefusal(t, err, "23514", "invalid withdrawal status transition broadcast -> queued")
}
