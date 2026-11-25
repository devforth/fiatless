package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"testing"
	"time"
)

// Fences the scanner once, at its first token balance read: after the leg's claim, before its locked checks.
type fencingTronNode struct {
	*tronLedgerNode
	once  sync.Once
	fence func()
}

func (n *fencingTronNode) TRC20BalanceAtHead(ctx context.Context, owner, contract string) (*big.Int, error) {
	n.once.Do(n.fence)
	return n.tronLedgerNode.TRC20BalanceAtHead(ctx, owner, contract)
}

// Only the scanner's back-pressure is waited out, and never past the deadline or a cancelled context.
func TestBackPressureWaitEndsAtItsDeadline(t *testing.T) {
	t.Parallel()
	far := time.Now().Add(time.Minute)
	if waitOutBackPressure(context.Background(), errors.New("node down"), far) {
		t.Fatal("waited out an error that is not the scanner's back-pressure")
	}
	if waitOutBackPressure(context.Background(), ErrCheckpointUnavailable, time.Now().Add(backPressureRetryInterval/2)) {
		t.Fatal("waited past the deadline")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if waitOutBackPressure(cancelled, ErrCheckpointUnavailable, far) {
		t.Fatal("waited on a cancelled context")
	}
	if !waitOutBackPressure(context.Background(), fmt.Errorf("observe: %w", ErrCheckpointUnavailable), far) {
		t.Fatal("did not wait out the scanner's back-pressure")
	}
}

// A claimed Tron leg whose scanner then fences waits under its own lease, and signs and sends on its one claim.
func TestAClaimedTronLegWaitsOutTheScannerUnderItsOwnLease(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	f.reserve(t)
	fenced := make(chan error, 1)
	healthy := f.worker.observation.node
	f.worker.observation.node = &fencingTronNode{tronLedgerNode: f.node, fence: func() {
		fenced <- f.db.Exec(`
			UPDATE chain_sync_checkpoints
			   SET scanner_stale = true, scanner_lag = NULL, last_error = 'reorg_projection_pending'
			 WHERE blockchain_id = ?`, f.blockchainID).Error
	}}
	done := make(chan error, 1)
	go func() { done <- f.worker.ProcessNext(context.Background()) }()
	defer func() { f.worker.observation.node = healthy }()

	select {
	case err := <-fenced:
		if err != nil {
			t.Fatal(err)
		}
	case err := <-done:
		t.Fatalf("the leg was processed without reading its wallet: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("no leg was claimed")
	}
	select {
	case err := <-done:
		t.Fatalf("the claimed leg gave up at once (%v) instead of waiting under its lease", err)
	case <-time.After(time.Second):
	}
	if waiting := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ? AND status = 'signing' AND attempt_count = 1`,
		f.blockchainID); waiting != 1 {
		t.Fatalf("%d legs hold their first claim while they wait, want 1", waiting)
	}

	if err := f.db.Exec(`
		UPDATE chain_sync_checkpoints SET scanner_stale = false, scanner_lag = 0, last_error = NULL
		 WHERE blockchain_id = ?`, f.blockchainID).Error; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the leg after the scanner came back: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the waiting leg never resumed")
	}
	if sent := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ? AND status = 'broadcast' AND attempt_count = 1`,
		f.blockchainID); sent != 1 || f.broadcaster.calls != 1 {
		t.Fatalf("%d legs sent on their one claim and %d broadcasts, want 1 and 1", sent, f.broadcaster.calls)
	}
}
