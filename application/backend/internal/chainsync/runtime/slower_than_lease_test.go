package runtime_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"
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
