package runtime_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	evmruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
)

// A block read in time whose write outlasts the scanner's lease names the write, never the node.
func TestABlockSlowerToWriteThanItsLeaseNamesTheWrite(t *testing.T) {
	bundle, _, blockchainID, db := provisionCatchUpRuntime(t, func(_ *evmruntime.Network, config *evmruntime.Config) {
		config.Schedule.ScannerDrainTimeout = time.Second
		config.Schedule.ScannerLeaseDuration = 3 * time.Second
		config.Schedule.ScannerCleanupTimeout = time.Second
		config.Schedule.ScannerLeaseSafetyMargin = 500 * time.Millisecond
	})
	// SHARE mode lets the scanner read and lock block rows but not insert one, as a long lock wait does.
	holder := db.Begin()
	t.Cleanup(func() { holder.Rollback() })
	if err := holder.Exec(`LOCK TABLE chain_blocks IN SHARE MODE`).Error; err != nil {
		t.Fatal(err)
	}
	err := runLiveTask(liveTaskOf(t, bundle, blockchainID))
	holder.Rollback()
	if !errors.Is(err, scan.ErrWriteInterrupted) || !strings.Contains(err.Error(), "network eip155:1 ") ||
		!strings.Contains(err.Error(), "block 34 was read, but its write did not finish inside the scanner's 3s lease") ||
		strings.Contains(err.Error(), "no block finished") {
		t.Fatalf("a block slower to write than its lease: %v", err)
	}
	if next := loadRuntimeCheckpoint(t, db, blockchainID).NextPosition; next != 34 {
		t.Fatalf("the cut write moved next_position to %d", next)
	}
	if err := runLiveTask(liveTaskOf(t, bundle, blockchainID)); err != nil {
		t.Fatalf("the run after the lock wait: %v", err)
	}
	if next := loadRuntimeCheckpoint(t, db, blockchainID).NextPosition; next <= 34 {
		t.Fatalf("the run after the lock wait left next_position at %d", next)
	}
}
