package runtime_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	chainruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// SOL-MAX: a block its node cannot deliver inside the scanner's lease is read again every cycle; the wait is named on
// the checkpoint, where /readyz and the runbook find it, and a family with no name for it is left as it was.
func TestARunCutAtItsLeaseNamesTheNodeTooSlowForTheBlock(t *testing.T) {
	for name, reason := range map[string]string{"named": "stub_node_slower_than_lease", "unnamed": ""} {
		t.Run(name, func(t *testing.T) {
			// The 2 s lease bounds the read at 1.5 s, past the 0.5 s run; block 2 takes longer than either.
			bundle, db, blockchainID := composeLeasedStub(t, slowSource{took: 10 * time.Second}, 500*time.Millisecond,
				0, 2*time.Second, reason)
			live := liveTask(t, bundle)
			// Block 1 first, inside the run.
			ctx, cancel := context.WithTimeout(t.Context(), live.Timeout)
			_ = live.Do(ctx)
			cancel()
			ctx, cancel = context.WithTimeout(t.Context(), live.Timeout)
			err := live.Do(ctx)
			cancel()
			var lastError sql.NullString
			var next int64
			if err := db.Raw(`SELECT last_error, next_position FROM chain_sync_checkpoints WHERE blockchain_id = ?`,
				blockchainID).Row().Scan(&lastError, &next); err != nil {
				t.Fatal(err)
			}
			if next != 2 {
				t.Fatalf("next_position %d, want 2: the slow block is never skipped", next)
			}
			if reason == "" {
				if lastError.Valid {
					t.Fatalf("an unnamed family's checkpoint reads %q, want it left as it was", lastError.String)
				}
				return
			}
			if lastError.String != reason || err == nil || !strings.Contains(err.Error(), reason) ||
				!strings.Contains(err.Error(), "ScannerBehindHead") {
				t.Fatalf("checkpoint last_error %q and run error %v, want %s named on both with the runbook",
					lastError.String, err, reason)
			}
		})
	}
}

// slowSource whose head read, once armed, waits past the run, as a node's 429 Retry-After keeps it.
type waitingHeadSource struct {
	slowSource
	armed *atomic.Bool
}

func (s waitingHeadSource) Heads(ctx context.Context) (scan.Heads, error) {
	if !s.armed.Load() {
		return s.slowSource.Heads(ctx)
	}
	<-ctx.Done()
	return scan.Heads{}, fmt.Errorf("the node asked, with a 429's Retry-After, to wait: %w", ctx.Err())
}

// One live run, cut before it reads block 2; its error and the checkpoint's name after it.
func cutRun(t *testing.T, bundle *chainruntime.Bundle[stubObservation], db *gorm.DB, blockchainID uuid.UUID) (
	error, sql.NullString) {
	t.Helper()
	live := liveTask(t, bundle)
	ctx, cancel := context.WithTimeout(t.Context(), live.Timeout)
	err := live.Do(ctx)
	cancel()
	var lastError sql.NullString
	var next int64
	if err := db.Raw(`SELECT last_error, next_position FROM chain_sync_checkpoints WHERE blockchain_id = ?`,
		blockchainID).Row().Scan(&lastError, &next); err != nil || next != 2 {
		t.Fatalf("next_position %d (%v), want 2: the run cut before block 2", next, err)
	}
	return err, lastError
}

// Codex R11: a head read cut at the run (a 429's Retry-After waited out among them) was named the node too slow for
// the block, and the name overwrote another the checkpoint held, or landed on a replica's newer step. Only the run's
// block read cut at the lease, on a checkpoint the cut left as it was, is named.
func TestOnlyABlockReadCutAtTheLeaseIsNamedSlowerThanIt(t *testing.T) {
	const reason = "stub_node_slower_than_lease"
	t.Run("a head read cut at the run", func(t *testing.T) {
		armed := new(atomic.Bool)
		bundle, db, blockchainID := composeSourced(t, scan.Envelopes[stubObservation](waitingHeadSource{armed: armed}),
			stubDecoder{}, 500*time.Millisecond, 0, 2*time.Second, reason)
		armed.Store(true)
		err, lastError := cutRun(t, bundle, db, blockchainID)
		if err == nil || !strings.Contains(err.Error(), "429") || lastError.Valid {
			t.Fatalf("run error %v and last_error %q, want the head read's cut and nothing named", err, lastError.String)
		}
	})
	t.Run("another name on the checkpoint", func(t *testing.T) {
		bundle, db, blockchainID := composeLeasedStub(t, slowSource{took: 10 * time.Second}, 500*time.Millisecond,
			0, 2*time.Second, reason)
		testutil.MustExec(t, db, `UPDATE chain_sync_checkpoints SET last_error = 'reorg_projection_pending'
			WHERE blockchain_id = ?`, blockchainID)
		if _, lastError := cutRun(t, bundle, db, blockchainID); lastError.String != "reorg_projection_pending" {
			t.Fatalf("last_error %q, want the fence's own name kept", lastError.String)
		}
	})
	t.Run("a replica holding the checkpoint", func(t *testing.T) {
		bundle, db, blockchainID := composeLeasedStub(t, slowSource{took: 10 * time.Second}, 500*time.Millisecond,
			0, 2*time.Second, reason)
		// Another replica claims the lease the moment the cut step returns it.
		testutil.MustExec(t, db, `
			CREATE FUNCTION public.another_replica_claims() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
			    UPDATE public.chain_sync_checkpoints
			       SET lease_owner = 'replica-b', lease_acquired_at = clock_timestamp(),
			           lease_expires_at = clock_timestamp() + interval '1 minute'
			     WHERE id = NEW.id;
			    RETURN NULL;
			END $$`)
		testutil.MustExec(t, db, `
			CREATE TRIGGER another_replica_claims AFTER UPDATE OF lease_owner ON public.chain_sync_checkpoints
			FOR EACH ROW WHEN (OLD.lease_owner IS NOT NULL AND NEW.lease_owner IS NULL)
			EXECUTE FUNCTION public.another_replica_claims()`)
		if _, lastError := cutRun(t, bundle, db, blockchainID); lastError.Valid {
			t.Fatalf("last_error %q on a checkpoint another replica holds, want it left alone", lastError.String)
		}
	})
}
