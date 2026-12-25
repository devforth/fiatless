package solanaoutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A halted, fenced, stale or failing scanner's silence proves nothing, whether the send left the row in signing or broadcast.
func TestAnUnhealthySolanaScannerProvesNoPayoutAbsent(t *testing.T) {
	for _, send := range []struct {
		name, status string
		sign         func(*fixture, *testing.T)
	}{
		{"unanswered", "signing", func(f *fixture, t *testing.T) { f.held(t, 100_000, 100_100) }},
		{"accepted", "broadcast", func(f *fixture, t *testing.T) { f.accepted(t, 100_000, 100_100) }},
	} {
		for _, state := range testutil.UnhealthyCheckpoints {
			t.Run(send.name+"/"+state.Name, func(t *testing.T) {
				f := newFixture(t)
				send.sign(f, t)
				f.recordIngestedHeight(t, pastExpiry)
				testutil.SetCheckpoint(t, f.db, f.blockchainID, chainsolana.Stream, state.Set)

				if got := f.scalar(t, `SELECT signed_sends_are_provably_absent(?, ?)::text`,
					f.withdrawalID, f.blockchainID); got != "false" {
					t.Fatalf("absence proven on an unhealthy checkpoint: %s", got)
				}
				if err := f.recoverAsRuntime(t, pastExpiry); !errors.Is(err, ErrStillLive) {
					t.Fatalf("recovery on an unhealthy checkpoint = %v, want ErrStillLive", err)
				}
				if got := f.status(t) + " holds=" + f.activeHolds(t); got != send.status+" holds=2" {
					t.Fatalf("withdrawal = %s, want still %s with both holds", got, send.status)
				}

				// The control: the scanner's next successful step makes the same chain a proof.
				testutil.SetCheckpoint(t, f.db, f.blockchainID, chainsolana.Stream, testutil.HealthyCheckpoint)
				if err := f.recoverAsRuntime(t, pastExpiry); err != nil {
					t.Fatalf("recovery on a healthy checkpoint past the horizon: %v", err)
				}
				if got := f.status(t) + " holds=" + f.activeHolds(t); got != "queued holds=0" {
					t.Fatalf("withdrawal = %s, want requeued with both holds released", got)
				}
			})
		}
	}
}

// As the lane's production role: the proof needs its EXECUTE grant.
func (f *fixture) recoverAsRuntime(t *testing.T, height uint64) error {
	t.Helper()
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(db *gorm.DB) {
		store, buildErr := NewStore(db)
		if buildErr != nil {
			t.Fatalf("build the store: %v", buildErr)
		}
		err = store.RecoverExpired(context.Background(), "recovery",
			[]uuid.UUID{f.blockchainID}, height, f.ingestion(height), time.Second)
	})
	return err
}

// The payout's first send is proven dead and the scanner goes stale before the second is signed: the claim waits, its
// attempt refunded, and signs once the scanner proves it again.
func TestASolanaPayoutTheSigningGuardRefusesSpendsNoAttempt(t *testing.T) {
	f := newFixture(t)
	f.accepted(t, 100_000, 100_100)
	if err := f.recover(t, pastExpiry, pastExpiry); err != nil {
		t.Fatalf("requeue the dead send: %v", err)
	}
	f.makeClaimable(t)
	stop := testutil.GoStaleAtSigning(t, f.db)
	node := &treasuryNode{treasury: fundedTreasury}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := range 2 {
			// The deferral reports the refusal; the row is what must say it waits.
			_ = worker.ProcessNext(context.Background())
			if got := f.outcome(t, f.withdrawalID); got != "queued/1/-/canonical_checkpoint_unavailable/0/1" {
				t.Fatalf("cycle %d = %s, want queued/1/-/canonical_checkpoint_unavailable/0/1", cycle, got)
			}
		}
		stop()
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("on a healthy scanner: %v", err)
		}
	})
	if got := f.outcome(t, f.withdrawalID); got != "broadcast/2/-/canonical_checkpoint_unavailable/2/2" || node.sent != 1 {
		t.Fatalf("on a healthy scanner = %s after %d sends, want it broadcast by a second signature and one send", got, node.sent)
	}
}
