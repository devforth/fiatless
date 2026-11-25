package evmsweep

import (
	"context"
	"errors"
	"testing"
	"time"

	"fiatless/internal/xrploutbound"

	"github.com/google/uuid"
)

// Round 29: a consolidation was signed to live until the node's ledger of four billion plus 20. A node that far past
// the scanner signs nothing now, and one at the lead's edge signs a window the scanner reads past.
func TestAnXRPLSweepSignsNoWindowPastWhatTheScannerReads(t *testing.T) {
	t.Parallel()
	fixture := newXRPLSweepFixture(t)
	ctx := context.Background()
	fixture.enrol(t)
	if err := fixture.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the XRP consolidation: %v", err)
	}
	lease, err := fixture.executions.ClaimPreparation(
		ctx, xrplSweepFixtureOwner, 2*time.Minute, []uuid.UUID{fixture.blockchainID},
	)
	if err != nil || lease == nil {
		t.Fatalf("claim the XRP consolidation for signing: lease=%v err=%v", lease, err)
	}
	for _, ledger := range []uint32{4_000_000_000, xrplSweepValidatedLedger + xrploutbound.MaxLedgerLead + 1} {
		fixture.node.reading.ValidatedLedger = ledger
		if _, err := fixture.executions.PrepareXRPLSignedAttempt(ctx, *lease, fixture.planning); !errors.Is(
			err, ErrCheckpointUnavailable) {
			t.Fatalf("a node at ledger %d = %v, want the scanner's back-pressure", ledger, err)
		}
		if got := fixture.scalar(t, `SELECT count(*) FROM evm_sweep_signed_transaction_intents WHERE blockchain_id = ?`,
			fixture.blockchainID); got != 0 {
			t.Fatalf("signed %d consolidations against the node's ledger %d", got, ledger)
		}
	}
	fixture.node.reading.ValidatedLedger = xrplSweepValidatedLedger + xrploutbound.MaxLedgerLead
	if _, err := fixture.executions.PrepareXRPLSignedAttempt(ctx, *lease, fixture.planning); err != nil {
		t.Fatalf("a node at the lead's edge: %v", err)
	}
	want := int64(xrplSweepValidatedLedger + xrploutbound.MaxLedgerLead + xrplSweepLedgerWindow)
	if got := fixture.scalar(t, `SELECT last_ledger_sequence FROM xrpl_sweep_transaction_intents WHERE blockchain_id = ?`,
		fixture.blockchainID); got != want {
		t.Fatalf("signed until ledger %d, want %d", got, want)
	}
}

// A node behind the scanner shortens no window: it counts from the last ledger the scanner read.
func TestAnXRPLSweepWindowCountsFromTheScannerWhenTheNodeLags(t *testing.T) {
	t.Parallel()
	fixture := newXRPLSweepFixture(t)
	fixture.advanceChain(t, 100)
	fixture.node.reading.ValidatedLedger = 50
	fixture.sweepToBroadcast(t)
	signed, _ := decodeSignedXRPLPayment(t, fixture.broadcaster.lastBlob)
	if signed.LastLedgerSequence != 100+xrplSweepLedgerWindow {
		t.Fatalf("signed until ledger %d, want %d", signed.LastLedgerSequence, 100+xrplSweepLedgerWindow)
	}
}
