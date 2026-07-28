package bitcoinoutbound

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// signAndLoseTheAnswer takes the withdrawal as far as one signed, sent
// transaction whose outcome was never learned, which is the only state from
// which exhaustion is reachable at all.
func (f *outboundFixture) signAndLoseTheAnswer(t *testing.T) PreparedTransaction {
	t.Helper()
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, 0,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendAmbiguous, "", errors.New("connection reset")
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	return prepared
}

// TestExhaustedSignedAttemptsAreFencedAndKeepEveryHold.
//
// Running out of attempts says nothing about the transaction. A signed Bitcoin
// transaction has no expiration: its bytes stay valid for as long as its inputs
// are unspent, so it can confirm years later. Treating the attempt counter as
// proof of a non-send — failing the withdrawal, releasing the holds, handing the
// coins back — would credit the project for money that can still leave, and then
// leave it invalid forever while the ledger says funded.
//
// So the only safe end is a fenced case with everything still held.
func TestExhaustedSignedAttemptsAreFencedAndKeepEveryHold(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	f.signAndLoseTheAnswer(t)

	// The retries run out. Nothing about the chain has changed, and the counter
	// is moved by lowering the ceiling rather than by writing the count: migration
	// 8 refuses an attempt count that changes outside a fenced signing claim, and
	// a fixture that could forge one would be testing a state production cannot
	// reach.
	mustExec(t, f.db, `
		UPDATE withdrawals SET max_attempts = attempt_count, updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID)

	// Through the worker: the lane has nothing claimable, which is exactly when a
	// permanently stuck row has to be found.
	if err := f.worker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}).
		ProcessNext(context.Background()); err != nil {
		t.Fatalf("idle cycle: %v", err)
	}

	if got := f.scalar(t, `
		SELECT status FROM outbound_reconciliation_cases WHERE withdrawal_id = ?
	`, f.withdrawalID); got != "operator_attention" {
		t.Fatalf("case status = %q, want operator_attention", got)
	}
	if got := f.scalar(t, `
		SELECT attention_reason_code FROM outbound_reconciliation_cases
		 WHERE withdrawal_id = ?`, f.withdrawalID); got != codeSignedAttemptsExhausted {
		t.Fatalf("attention reason = %q, want %q", got, codeSignedAttemptsExhausted)
	}
	if got := f.scalar(t, `SELECT last_error FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != codeSignedAttemptsExhausted {
		t.Fatalf("withdrawal reports %q, want %q", got, codeSignedAttemptsExhausted)
	}

	// NOTHING WAS RELEASED. This is the whole point of the test.
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'`, f.withdrawalID); got != "2" {
		t.Fatalf("%s active ledger holds after fencing, want the original 2", got)
	}
	if got := f.scalar(t, `
		SELECT status FROM bitcoin_utxo_reservations WHERE withdrawal_id = ?
	`, f.withdrawalID); got != "active" {
		t.Fatalf("the coin reservation is %q after fencing, want active", got)
	}
	if got := f.scalar(t, `
		SELECT status FROM bitcoin_utxos WHERE blockchain_id = ?`,
		f.blockchainID); got != "reserved" {
		t.Fatalf("the coin is %q after fencing; a signed transaction never expires", got)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "queued" {
		t.Fatalf("withdrawal is %q; fencing must not decide its outcome", got)
	}

	// And it is not opened twice, because a second case would report a second
	// incident for one stuck payment.
	if err := f.worker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}).
		ProcessNext(context.Background()); err != nil {
		t.Fatalf("second idle cycle: %v", err)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM outbound_reconciliation_cases WHERE withdrawal_id = ?
	`, f.withdrawalID); got != "1" {
		t.Fatalf("%s operator cases for one withdrawal, want 1", got)
	}
}

// TestAConfirmedConflictingSpendIsFencedRatherThanFailed. The reserved coins
// were taken by a transaction this system did not sign, which makes the signed
// one impossible forever — but where the money went is not a question this lane
// can answer, and migration 42 refuses a re-signing over different coins. There
// is no automated ending, so there is a case.
func TestAConfirmedConflictingSpendIsFencedRatherThanFailed(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	f.signAndLoseTheAnswer(t)

	// Spent by a transaction this system never signed.
	f.observeSpend(t, "0x"+strings.Repeat("9f", 32), []string{"0x" + nonPalindromicTxID + ":0"})

	if err := f.worker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}).
		ProcessNext(context.Background()); err != nil {
		t.Fatalf("idle cycle: %v", err)
	}
	if got := f.scalar(t, `
		SELECT attention_reason_code FROM outbound_reconciliation_cases
		 WHERE withdrawal_id = ?`, f.withdrawalID); got != codeSignedCoinsSpentElsewhere {
		t.Fatalf("attention reason = %q, want %q", got, codeSignedCoinsSpentElsewhere)
	}
	// The holds stay: nothing here proves the recipient was not paid, and nothing
	// proves they were.
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'`, f.withdrawalID); got != "2" {
		t.Fatalf("%s active holds after a foreign spend, want 2", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM project_asset_postings WHERE withdrawal_id = ?
	`, f.withdrawalID); got != "0" {
		t.Fatalf("%s postings for a payment nothing can attribute", got)
	}
}

// TestFencingNeverPreemptsAnAdoptableWithdrawal. If the transaction is on chain
// the lane finishes it by itself, and calling that an incident would put a
// completed payment in front of a human for no reason.
func TestFencingNeverPreemptsAnAdoptableWithdrawal(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	sent := f.signAndLoseTheAnswer(t)

	// Exhausted AND landed.
	mustExec(t, f.db, `
		UPDATE withdrawals SET max_attempts = attempt_count, updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID)
	f.observeSpend(t, sent.TxID, []string{"0x" + nonPalindromicTxID + ":0"})

	if _, err := f.store.ParkUnresolvableSigning(
		context.Background(), []uuid.UUID{f.blockchainID}, "worker-1",
	); !errors.Is(err, ErrNothingToPark) {
		t.Fatalf("fencing returned %v for an adoptable withdrawal, want ErrNothingToPark", err)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM outbound_reconciliation_cases WHERE withdrawal_id = ?
	`, f.withdrawalID); got != "0" {
		t.Fatalf("%s operator cases opened for a payment the lane can finish itself", got)
	}
}

// TestFencingIgnoresAWithdrawalThatNeverSigned. No bytes exist on any network
// and no coins are held, so it is an ordinary retry rather than an incident.
func TestFencingIgnoresAWithdrawalThatNeverSigned(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	// Claimed once and released without ever signing, then exhausted.
	execution := f.claim(t)
	if err := f.store.ReleaseClaim(
		context.Background(), execution.Lease, 0, CodeFeeEstimateUnavailable); err != nil {
		t.Fatalf("release: %v", err)
	}
	mustExec(t, f.db, `
		UPDATE withdrawals SET max_attempts = attempt_count, updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID)

	if _, err := f.store.ParkUnresolvableSigning(
		context.Background(), []uuid.UUID{f.blockchainID}, "worker-1",
	); !errors.Is(err, ErrNothingToPark) {
		t.Fatalf("fencing returned %v for an unsigned withdrawal, want ErrNothingToPark", err)
	}
}
