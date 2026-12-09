package xrploutbound

import (
	"context"
	"fmt"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Balances and the funding gate read the reserve whether or not a payout is due; the observer never looks at payouts.
func TestTheReserveObserverReadsOnlyAMissingOrStaleReading(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	node := &reserveNode{balance: 50_000_000}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatalf("build the runtime store: %v", err)
		}
		observer, err := NewReserveObserver(store, node, treasuryAddress, []uuid.UUID{f.blockchainID})
		if err != nil {
			t.Fatalf("build the observer: %v", err)
		}
		// The fixture's payout is due: that is the payout lane's reason to read, not this one's.
		for cycle := 0; cycle < 3; cycle++ {
			if err := observer.Refresh(context.Background()); err != nil {
				t.Fatalf("cycle %d: %v", cycle, err)
			}
		}
		if node.reads != 1 {
			t.Fatalf("three cycles read the treasury %d times, want once", node.reads)
		}

		mustExec(t, f.db, `
			UPDATE xrpl_account_reserves SET observed_at = observed_at - interval '11 minutes'
			 WHERE blockchain_id = ?`, f.blockchainID)
		if err := observer.Refresh(context.Background()); err != nil {
			t.Fatalf("a stale reading: %v", err)
		}
		if node.reads != 2 {
			t.Fatalf("a stale reading was read %d times in all, want 2", node.reads)
		}

		// An account never funded has nothing to record, and that is no fault.
		mustExec(t, f.db, `
			UPDATE xrpl_account_reserves SET observed_at = observed_at - interval '11 minutes'
			 WHERE blockchain_id = ?`, f.blockchainID)
		node.readErr = fmt.Errorf("%w: XRPL account_info failed: actNotFound", ErrAccountNotFound)
		if err := observer.Refresh(context.Background()); err != nil {
			t.Fatalf("an unfunded treasury: %v", err)
		}
		if node.reads != 3 {
			t.Fatalf("an unfunded treasury was read %d times in all, want 3", node.reads)
		}
	})
	if got := f.scalar(t, `
		SELECT xrp_balance_drops || '/' || reserve_base_drops FROM xrpl_account_reserves
		 WHERE blockchain_id = ? AND account_address = ?`, f.blockchainID, treasuryAddress); got != "50000000/10000000" {
		t.Fatalf("reading = %s, want 50000000/10000000", got)
	}
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "queued/0" {
		t.Fatalf("the observer touched a payout: %s", got)
	}
}
