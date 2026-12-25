package tronoutbound

import (
	"context"
	"strings"
	"testing"
	"time"

	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// As the lane's production role: the proof and its helper need their EXECUTE grants.
func (f adoptionFixture) recoverAsRuntime(t *testing.T) {
	t.Helper()
	f.asRuntime(t, stubNode{}, func(_ *Store, worker *Worker) {
		if err := worker.RecoverExpired(context.Background()); err != nil {
			t.Fatalf("recovery: %v", err)
		}
	})
}

// A payout requeued while its bytes can still land would be paid twice: Tron has no nonce to stop the second.
func (f adoptionFixture) requireStillHeld(t *testing.T) {
	t.Helper()
	f.recoverAsRuntime(t)
	if got := f.scalar(t, `
		SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'broadcast'
	`, f.withdrawalID); got != 1 {
		t.Fatalf("withdrawal = %q, want still broadcast", f.text(t, withdrawalState, f.withdrawalID))
	}
	if got := f.activeHolds(t); got != 2 {
		t.Fatalf("active holds = %d, want both kept", got)
	}
	err := f.db.Exec(`
		UPDATE withdrawals
		   SET status = 'queued', next_attempt_at = clock_timestamp(),
		       tx_hash = NULL, broadcast_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'broadcast'`, f.withdrawalID).Error
	assertPostgresRefusal(t, err, "23514", "invalid withdrawal status transition broadcast -> queued")
}

func (f adoptionFixture) requireRequeued(t *testing.T) {
	t.Helper()
	f.recoverAsRuntime(t)
	if got, want := f.text(t, withdrawalState, f.withdrawalID),
		"queued - expired_without_inclusion attempts=1 fence=1 lease=none ready"; got != want {
		t.Fatalf("withdrawal after recovery = %q, want %q", got, want)
	}
	if got := f.activeHolds(t); got != 0 {
		t.Fatalf("active holds = %d after the requeue, want none", got)
	}
}

// The scanner could still rewind a block past the expiration and include the bytes on the new branch.
func TestADroppedTronPayoutWaitsUntilItsBlockIsBelowTheRewindDepth(t *testing.T) {
	fixture := newAdoptionFixture(t)
	prepared := fixture.signAccepted(t, 2*time.Second)
	fixture.waitForClock(t, prepared.Expiration)
	var now time.Time
	if err := fixture.db.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		t.Fatal(err)
	}
	fixture.ingestBlockAt(t, now)
	fixture.buryChain(t, chaintron.AbsenceProofDepth-1)
	fixture.requireStillHeld(t)

	fixture.buryChain(t, 1)
	fixture.requireRequeued(t)
}

// One expired payout meets each unhealthy state in turn, healed at the same tip before the next.
func TestAnUnhealthyTronScannerProvesNoPayoutAbsent(t *testing.T) {
	fixture := newAdoptionFixture(t)
	prepared := fixture.signAccepted(t, 2*time.Second)
	fixture.waitForExpiry(t, prepared.Expiration)
	tip := fixture.scalar(t, `
		SELECT next_position - 1 FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?`,
		fixture.blockchainID, chaintron.Stream)
	for _, state := range testutil.UnhealthyCheckpoints {
		t.Run(state.Name, func(t *testing.T) {
			testutil.SetCheckpoint(t, fixture.db, fixture.blockchainID, chaintron.Stream, state.Set)
			fixture.requireStillHeld(t)
			testutil.MoveCheckpoint(t, fixture.db, fixture.blockchainID, chaintron.Stream, tip)
		})
	}

	// The control: the scanner's next successful step makes the same chain a proof.
	fixture.buryChain(t, 1)
	fixture.requireRequeued(t)
}

// The payout's first send is proven dead and the scanner goes stale before the second is signed: the claim waits, its
// attempt refunded, and signs once the scanner proves it again.
func TestATronPayoutTheSigningGuardRefusesSpendsNoAttempt(t *testing.T) {
	f := newAdoptionFixture(t)
	f.waitForExpiry(t, f.signAccepted(t, 2*time.Second).Expiration)
	f.requireRequeued(t)
	stop := testutil.GoStaleAtSigning(t, f.db)
	node := &treasuryNode{trx: plentySun}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := range 2 {
			// The deferral reports the refusal; the row is what must say it waits.
			_ = worker.ProcessNext(context.Background())
			if got := f.text(t, payoutRow, f.withdrawalID); got != "queued/1/-/canonical_checkpoint_unavailable/0" {
				t.Fatalf("cycle %d = %s, want queued/1/-/canonical_checkpoint_unavailable/0", cycle, got)
			}
		}
		stop()
		f.cycle(t, worker, 1)
	})
	if got := f.text(t, payoutRow, f.withdrawalID); !strings.HasPrefix(got, "broadcast/2/") || node.sent != 1 {
		t.Fatalf("on a healthy scanner = %s after %d sends, want broadcast/2 and one", got, node.sent)
	}
}
