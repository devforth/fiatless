package historybackfill_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// The poison is per-wallet and retryable, so it stays in the pending set pass after pass.
func TestARetryablePoisonCannotStarveTheEnrollmentQueue(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour)

	// Oldest, so it heads the scan.
	poisoned := fixture.seedWallet(t, "poisoned-retryable", base, 1)
	poisonWalletEnrollment(t, fixture, poisoned)
	healthy := []uuid.UUID{
		fixture.seedWallet(t, "healthy-a", base.Add(time.Second), 1),
		fixture.seedWallet(t, "healthy-b", base.Add(2*time.Second), 1),
	}

	enqueuer := fixture.enqueuer(t)
	result, err := enqueuer.EnqueueExistingWallets(
		ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5)
	if err == nil || !strings.Contains(err.Error(), "poisoned wallet") {
		t.Fatalf("first pass error = %v, want the poisoned wallet's retryable reason", err)
	}
	if result.Processed != len(healthy) {
		t.Fatalf("first pass processed %d wallets, want %d: the head-of-line "+
			"retryable failure starved the wallets behind it",
			result.Processed, len(healthy))
	}
	for index, walletID := range healthy {
		if state := fixture.state(t, walletID); state.Jobs == 0 {
			t.Fatalf("healthy wallet %d was not enrolled on the first pass: %#v",
				index, state)
		}
	}
	if state := fixture.state(t, poisoned); state.SyncStatus != "pending" || state.Attempts != 1 {
		t.Fatalf("poisoned wallet after one pass = %#v, want pending with 1 attempt "+
			"— a wallet that left the pending set would not test starvation", state)
	}

	latecomer := fixture.seedWallet(t, "latecomer", base.Add(3*time.Second), 1)
	second, err := enqueuer.EnqueueExistingWallets(
		ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5)
	if err == nil || !strings.Contains(err.Error(), "poisoned wallet") {
		t.Fatalf("second pass error = %v, want the poison to still be reported", err)
	}
	if second.Processed != 1 {
		t.Fatalf("second pass processed %d wallets, want 1: a wallet queued behind "+
			"an unresolved retryable poison was not enrolled", second.Processed)
	}
	if state := fixture.state(t, latecomer); state.Jobs == 0 {
		t.Fatalf("the latecomer was never enrolled: %#v", state)
	}

	for pass := 3; pass <= historybackfill.DefaultEnrollmentMaxAttempts; pass++ {
		if _, err := enqueuer.EnqueueExistingWallets(
			ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5); err == nil {
			t.Fatalf("pass %d silently accepted a wallet it cannot enroll", pass)
		}
	}
	state := fixture.state(t, poisoned)
	if state.SyncStatus != "failed" {
		t.Fatalf("the poisoned wallet is %q after its whole budget, want failed: "+
			"a wallet left at pending with a spent budget is invisible to every "+
			"operator view", state.SyncStatus)
	}
	if state.FailureCode == nil || *state.FailureCode != "history_enrollment_failed" {
		t.Fatalf("poisoned wallet failure code = %v, want the reason an operator "+
			"has to act on", state.FailureCode)
	}
	if state.Jobs != 0 {
		t.Fatalf("the poisoned wallet created %d jobs despite never enrolling", state.Jobs)
	}

	final, err := enqueuer.EnqueueExistingWallets(
		ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5)
	if err != nil || final.Processed != 0 || final.Remaining != 0 {
		t.Fatalf("final pass = %#v, %v; want an empty, healthy queue", final, err)
	}
}

// Fails only this wallet's enrollment, retryably, as any database refusal of its job does.
func poisonWalletEnrollment(t *testing.T, fixture *enrollmentFixture, walletID uuid.UUID) {
	t.Helper()
	testutil.MustExec(t, fixture.db, fmt.Sprintf(`
		CREATE FUNCTION poison_history_enrollment() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
		    IF NEW.deposit_wallet_id = '%s' THEN RAISE EXCEPTION 'poisoned wallet'; END IF;
		    RETURN NEW;
		END $$`, walletID))
	testutil.MustExec(t, fixture.db, `CREATE TRIGGER poison_history_enrollment BEFORE INSERT ON history_backfill_jobs
		FOR EACH ROW EXECUTE FUNCTION poison_history_enrollment()`)
}
