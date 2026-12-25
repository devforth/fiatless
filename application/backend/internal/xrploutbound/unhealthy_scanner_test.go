package xrploutbound

import (
	"context"
	"errors"
	"testing"

	chainxrpl "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A halted, fenced, stale or failing scanner may rewind the ledgers it read past the window and find the payout there.
func TestAnUnhealthyXRPLScannerProvesNoPayoutAbsent(t *testing.T) {
	t.Parallel()
	for _, state := range testutil.UnhealthyCheckpoints {
		t.Run(state.Name, func(t *testing.T) {
			f := newFixture(t)
			hash := f.signings(t, false, SendAmbiguous)[0].TxHash
			f.observeOutcomeAt(t, hash, 12, true, 1008)
			f.revert(t, hash)
			f.ingestThrough(t, closedAfter(1020)+1)
			testutil.SetCheckpoint(t, f.db, f.blockchainID, chainxrpl.Stream, state.Set)

			if got := f.provablyAbsent(t); got != "false" {
				t.Fatalf("absence proven on an unhealthy checkpoint: %s", got)
			}
			if err := f.recoverAsRuntime(t); !errors.Is(err, ErrNothingToRecover) {
				t.Fatalf("recovery on an unhealthy checkpoint = %v, want ErrNothingToRecover", err)
			}
			if got := f.status(t) + " holds=" + f.activeHolds(t); got != "broadcast holds=2" {
				t.Fatalf("withdrawal = %s, want still broadcast with both holds", got)
			}
			assertPostgresRefusal(t, f.db.Exec(`
				UPDATE withdrawals
				   SET status = 'queued', next_attempt_at = clock_timestamp(),
				       tx_hash = NULL, broadcast_at = NULL, updated_at = clock_timestamp()
				 WHERE id = ? AND status = 'broadcast'`, f.withdrawalID).Error,
				"23514", "invalid withdrawal status transition broadcast -> queued")

			// The control: the scanner's next successful step makes the same ledgers a proof.
			f.ingestThrough(t, closedAfter(1020)+2)
			if err := f.recoverAsRuntime(t); err != nil {
				t.Fatalf("recovery on a healthy checkpoint past the window: %v", err)
			}
			if got := f.status(t) + " holds=" + f.activeHolds(t); got != "queued holds=0" {
				t.Fatalf("withdrawal = %s, want requeued with both holds released", got)
			}
		})
	}
}

// As the lane's production role: the proof needs its EXECUTE grant.
func (f *fixture) recoverAsRuntime(t *testing.T) error {
	t.Helper()
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(db *gorm.DB) {
		store, buildErr := NewStore(db)
		if buildErr != nil {
			t.Fatalf("build the store: %v", buildErr)
		}
		err = store.Recover(context.Background(), "recovery-1", []uuid.UUID{f.blockchainID}, 0, untouchedTreasury)
	})
	return err
}

// The payout's first send is proven dead and the scanner goes stale before the second is signed: the claim waits, its
// attempt refunded, and signs once the scanner proves it again.
func TestAnXRPLPayoutTheSigningGuardRefusesSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	execution := f.claim(t)
	// At 8, so the second at the node's own 7 is another transaction the ledger takes.
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(8, 1000))
	if err != nil {
		t.Fatalf("the first signature: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, 0,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendRejected, "", errors.New("tefBAD_AUTH")
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	f.ingestThrough(t, 1040)
	stop := testutil.GoStaleAtSigning(t, f.db)
	// The node's ledger, 900 and this, is past the first send's window and inside what the scanner read.
	node := &reserveNode{balance: 50_000_000, ledger: 122}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := range 2 {
			// The deferral reports the refusal; the row is what must say it waits.
			_ = worker.ProcessNext(context.Background())
			if got := f.outcome(t, f.withdrawalID); got != "queued/1/-/canonical_checkpoint_unavailable/2/1" {
				t.Fatalf("cycle %d = %s, want queued/1/-/canonical_checkpoint_unavailable/2/1", cycle, got)
			}
			f.due(t, f.withdrawalID)
		}
		stop()
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("on a healthy scanner: %v", err)
		}
	})
	if got := f.outcome(t, f.withdrawalID); got != "broadcast/2/-/canonical_checkpoint_unavailable/2/2" || node.submitted != 1 {
		t.Fatalf("on a healthy scanner = %s after %d submits, want it broadcast by a second signature and one submit", got, node.submitted)
	}
}
