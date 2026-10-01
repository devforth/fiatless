package scan

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestANamedReadFailureIsRecordedAndTheSameBlockIsReadAgain(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	exposeChain(fixture, 2, 3)
	cause := errors.New("debug_traceBlockByNumber: missing trie node")
	fixture.source.setBlockError(2, &ReadFailure{Reason: "test_node_state_unavailable", Err: cause})

	_, err := fixture.scanner.RunOnce(context.Background())
	if !errors.Is(err, cause) || !strings.HasPrefix(err.Error(), "test_node_state_unavailable: ") {
		t.Fatalf("step error = %v, want the named reason in front of the node's answer", err)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.LastError == nil || *checkpoint.LastError != "test_node_state_unavailable" ||
		!checkpoint.ScannerStale || checkpoint.NextPosition != 2 {
		t.Fatalf("checkpoint = last_error %v, stale %v, next %d; want the reason, stale, still at 2",
			checkpoint.LastError, checkpoint.ScannerStale, checkpoint.NextPosition)
	}

	fixture.source.setBlock(emptyBlock(2, testHash(2), testHash(1)))
	stepTo(t, fixture.scanner, 2)
	if checkpoint := fixture.checkpoint(t); checkpoint.LastError != nil || checkpoint.NextPosition != 3 {
		t.Fatalf("after the node recovered: last_error %v, next %d", checkpoint.LastError, checkpoint.NextPosition)
	}
}

func TestAnUnnamedReadFailureIsStillReadBlockFailed(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	exposeChain(fixture, 2, 3)
	cause := errors.New("connection reset")
	fixture.source.setBlockError(2, cause)
	if _, err := fixture.scanner.RunOnce(context.Background()); !errors.Is(err, cause) ||
		!strings.HasPrefix(err.Error(), "read_block_failed: ") {
		t.Fatalf("step error = %v, want read_block_failed in front of the node's answer", err)
	}
	if checkpoint := fixture.checkpoint(t); checkpoint.LastError == nil || *checkpoint.LastError != "read_block_failed" {
		t.Fatalf("last_error = %v, want read_block_failed", checkpoint.LastError)
	}
}
