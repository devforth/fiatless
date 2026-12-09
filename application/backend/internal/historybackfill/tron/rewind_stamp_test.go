package tron

import (
	"context"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
)

// R19B-M5: a rewind waiting behind a history page's KEY SHARE stamped reverted_at with its transaction's start, so a
// confirmation committed during the wait broke ck_chain_transactions_state_timestamps and the step failed.
func TestARewindThatWaitedForAPageStampsItsRevertAfterAConfirmationMeanwhile(t *testing.T) {
	lane := newRaceLane(t, 2)
	lane.createAndEnroll(t)
	lane.node.switchTo("A", 3)
	lane.scanTo(t, 4)
	ctx := context.Background()

	page := lane.runtime.Begin()
	t.Cleanup(func() { page.Rollback() })
	held := make(chan error, 1)
	lane.node.mu.Lock()
	// After the reorg fence commits and before the rewind's transaction locks the checkpoint.
	lane.node.beforeHeader = func() {
		held <- page.Exec(`SELECT next_position FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?
			FOR KEY SHARE`, lane.networkID, chaintron.Stream).Error
	}
	lane.node.mu.Unlock()
	lane.node.switchTo("B", 5)
	type step struct {
		result scan.Result
		err    error
	}
	done := make(chan step, 1)
	go func() {
		result, err := lane.scanner.RunOnce(ctx)
		done <- step{result, err}
	}()
	if err := <-held; err != nil {
		t.Fatalf("hold the page's KEY SHARE: %v", err)
	}
	waiting := false
	for deadline := time.Now().Add(10 * time.Second); !waiting && time.Now().Before(deadline); {
		var blocked int64
		// As the runtime role: only its own sessions' wait events are visible to it.
		if err := lane.runtime.Raw(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock'`).Row().Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		waiting = blocked > 0
		time.Sleep(5 * time.Millisecond)
	}
	if !waiting {
		t.Fatal("premise: the rewind never waited for the page")
	}
	// KEY SHARE, as the page: the worker confirms the deposit while the rewind waits.
	drainCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := confirmationworker.Drain(drainCtx, lane.processor, lane.networkID, chaintron.Stream, 64); err != nil {
		t.Fatalf("drain during the rewind's wait: %v", err)
	}
	if got := lane.ledger(t); got.TxState != "confirmed" || got.Net != "5" {
		t.Fatalf("premise: during the rewind's wait the deposit is %s and the ledger nets %s; want confirmed, 5",
			got.TxState, got.Net)
	}
	if err := page.Commit().Error; err != nil {
		t.Fatal(err)
	}
	rewound := <-done
	if rewound.err != nil || rewound.result.Outcome != scan.OutcomeRewound {
		t.Fatalf("the rewind that waited: %+v, %v; want rewound", rewound.result, rewound.err)
	}
	var stale bool
	var lastError *string
	if err := lane.db.Raw(`SELECT scanner_stale, last_error FROM chain_sync_checkpoints
		WHERE blockchain_id = ? AND stream = ?`, lane.networkID, chaintron.Stream).Row().Scan(&stale, &lastError); err != nil {
		t.Fatal(err)
	}
	if stale || lastError != nil {
		t.Fatalf("after the rewind the checkpoint is stale %v with last_error %v; want it healthy", stale, lastError)
	}
	if got := lane.ledger(t); got.TxState != "reverted" || got.Net != "0" {
		t.Fatalf("after the rewind the deposit is %s and the ledger nets %s; want reverted, 0", got.TxState, got.Net)
	}
}
