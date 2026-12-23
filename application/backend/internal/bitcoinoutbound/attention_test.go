package bitcoinoutbound

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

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

func TestExhaustedSignedAttemptsAreFencedAndKeepEveryHold(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	f.signAndLoseTheAnswer(t)

	// Lower the ceiling instead of writing the count: the schema refuses a count change outside a claim.
	mustExec(t, f.db, `
		UPDATE withdrawals SET max_attempts = attempt_count, updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID)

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
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		api, err := repositories.NewSQLExternalAPIStore(runtime, []uuid.UUID{f.blockchainID},
			nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		shown, err := api.GetWithdrawal(context.Background(), f.withdrawalID)
		if err != nil {
			t.Fatal(err)
		}
		if shown.WaitingReason == nil || *shown.WaitingReason != "needs_operator" {
			t.Fatalf("the API shows the fenced payout waiting for %+v, want needs_operator", shown)
		}
	})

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

func TestAConfirmedConflictingSpendIsFencedRatherThanFailed(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	f.signAndLoseTheAnswer(t)

	f.observeSpend(t, strings.Repeat("9f", 32), []string{nonPalindromicTxID + ":0"})

	if err := f.worker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}).
		ProcessNext(context.Background()); err != nil {
		t.Fatalf("idle cycle: %v", err)
	}
	if got := f.scalar(t, `
		SELECT attention_reason_code FROM outbound_reconciliation_cases
		 WHERE withdrawal_id = ?`, f.withdrawalID); got != codeSignedCoinsSpentElsewhere {
		t.Fatalf("attention reason = %q, want %q", got, codeSignedCoinsSpentElsewhere)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'`, f.withdrawalID); got != "2" {
		t.Fatalf("%s active holds after a foreign spend, want 2", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM ledger_postings WHERE withdrawal_id = ?
	`, f.withdrawalID); got != "0" {
		t.Fatalf("%s postings for a payment nothing can attribute", got)
	}
}

func TestFencingNeverPreemptsAnAdoptableWithdrawal(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	sent := f.signAndLoseTheAnswer(t)

	mustExec(t, f.db, `
		UPDATE withdrawals SET max_attempts = attempt_count, updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID)
	f.observeSpend(t, sent.TxID, []string{nonPalindromicTxID + ":0"})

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

func TestFencingIgnoresAWithdrawalThatNeverSigned(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	execution := f.claim(t)
	if err := f.store.ReleaseClaim(
		context.Background(), execution.Lease, 0, CodeSigningFailed); err != nil {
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

// Closing a case moves no money, so its payout still matches: it is not parked again, and the next payout is.
func TestAClosedCaseDoesNotKeepTheNextPayoutFromItsOwn(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{ops.CaseResolved, ops.CaseCancelled} {
		t.Run(outcome, func(t *testing.T) {
			t.Parallel()
			f := newOutboundFixture(t)
			networks := []uuid.UUID{f.blockchainID}
			exhaust := func(coin string) {
				t.Helper()
				f.fund(t, coin, 0, 900_000)
				f.signAndLoseTheAnswer(t)
				mustExec(t, f.db, `
					UPDATE withdrawals SET max_attempts = attempt_count, updated_at = clock_timestamp()
					 WHERE id = ?`, f.withdrawalID)
			}
			exhaust(nonPalindromicTxID)
			closed := f.withdrawalID
			first, err := f.store.ParkUnresolvableSigning(context.Background(), networks, "worker-1")
			if err != nil {
				t.Fatalf("park the first payout: %v", err)
			}
			if _, err := ops.ResolveCase(context.Background(), f.db, ops.ResolveCaseRequest{
				CaseID: first, Outcome: outcome, Code: "will_not_land", Operator: "operator@example.test",
				Reason: "looked at by hand",
			}); err != nil {
				t.Fatalf("close the first case: %v", err)
			}

			f.withdrawalID = f.seedWithdrawal(t, "0.004")
			exhaust(strings.Repeat("7c", 32))
			if _, err := f.store.ParkUnresolvableSigning(context.Background(), networks, "worker-1"); err != nil {
				t.Fatalf("park the second payout: %v", err)
			}
			const cases = `SELECT string_agg(status, ',') FROM outbound_reconciliation_cases WHERE withdrawal_id = ?`
			if got := f.scalar(t, cases, f.withdrawalID); got != "operator_attention" {
				t.Fatalf("the second payout's cases = %q, want operator_attention", got)
			}
			if got := f.scalar(t, cases, closed); got != outcome {
				t.Fatalf("the first payout's cases = %q, want the closed one alone", got)
			}
			if _, err := f.store.ParkUnresolvableSigning(context.Background(), networks, "worker-1"); !errors.Is(err,
				ErrNothingToPark) {
				t.Fatalf("with both looked at, parking = %v, want nothing to park", err)
			}
		})
	}
}
