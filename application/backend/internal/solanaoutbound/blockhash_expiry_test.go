package solanaoutbound

import (
	"context"
	"testing"

	"fiatless/internal/outbound"
)

// Round 29 hostile-node review (R29N-SOL-EXPIRY): the expiry was the node's lastValidBlockHeight, so a provider that
// withheld the first transfer and understated it got a second one signed while the first could still land.

// A provider that answers every send as accepted and forwards none until it chooses.
type withholdingNode struct {
	*treasuryNode
	sent []string
}

func (n *withholdingNode) Send(_ context.Context, encoded string) (SendOutcome, string, error) {
	n.sent = append(n.sent, encoded)
	return SendAccepted, "provider", nil
}

// The scanner holds the blockhash at 100,000, so the transfer stays valid through height 100,151: nothing re-signs
// before the scanner has read that block, whatever any node says the expiry is.
func TestAPayoutIsNotSignedAgainWhileItsFirstTransferCanStillLand(t *testing.T) {
	f := newFixture(t)
	node := &withholdingNode{treasuryNode: &treasuryNode{treasury: fundedTreasury}}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("first cycle: %v", err)
		}
		if len(node.sent) != 1 {
			t.Fatalf("sent %d transfers in the first cycle, want 1", len(node.sent))
		}
		// The old attack's lie (+10), the expiry itself, and the block past it: the first transfer can land in each.
		for _, height := range []uint64{scannedHeight + 10, scannedHeight + maxBlockhashWindow} {
			f.advanceScanner(t, height)
			if err := worker.RecoverExpired(context.Background()); err != nil {
				t.Fatalf("recovery at height %d: %v", height, err)
			}
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("cycle at height %d: %v", height, err)
			}
			if got := f.status(t); len(node.sent) != 1 || got != "broadcast" {
				t.Fatalf("at scanned height %d the payout is %s with %d transfers handed over; the first one's "+
					"blockhash (height %d) is valid until %d", height, got, len(node.sent), scannedHeight,
					scannedHeight+maxBlockhashWindow+1)
			}
		}
	})
	got := f.scalar(t, `SELECT string_agg(intent.signed_at_block_height || '-' || intent.last_valid_block_height, ',')
		FROM solana_transaction_intents AS intent WHERE intent.withdrawal_id = ?`, f.withdrawalID)
	if got != "100000-100150" {
		t.Fatalf("intents = %s, want one anchored at the scanner's height: 100000-100150", got)
	}
}

// The schema's own proof, which a requeue of a broadcast payout must pass whatever the lane asked: the block one past
// lastValidBlockHeight can still carry the transfer, so it must be read first.
func TestTheSchemaRequeuesABroadcastPayoutOnlyOnceTheBlockPastItsExpiryIsRead(t *testing.T) {
	f := newFixture(t)
	f.accepted(t, 100_000, 100_100)
	requeue := func() error {
		return f.db.Exec(`
			UPDATE withdrawals
			   SET status = 'queued', next_attempt_at = clock_timestamp(),
			       tx_hash = NULL, broadcast_at = NULL, updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'broadcast'`, f.withdrawalID).Error
	}
	f.recordIngestedHeight(t, 100_100)
	assertPostgresRefusal(t, requeue(), "23514", "invalid withdrawal status transition broadcast -> queued")
	f.recordIngestedHeight(t, 100_101)
	if err := outbound.ReleaseHolds(f.db, f.withdrawalID, "test", "blockhash_expired_without_inclusion"); err != nil {
		t.Fatalf("release the holds: %v", err)
	}
	if err := requeue(); err != nil {
		t.Fatalf("a requeue with the block past the expiry read = %v, want it admitted", err)
	}
}

// Once the scanner has read the block past the expiry with the transfer absent, the payout signs again at once,
// never parked until a later height a node might name.
func TestAPayoutIsSignedAgainOnceTheScannerReadsPastItsExpiry(t *testing.T) {
	f := newFixture(t)
	node := &withholdingNode{treasuryNode: &treasuryNode{treasury: fundedTreasury}}
	var second string
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("first cycle: %v", err)
		}
		second = f.advanceScanner(t, scannedHeight+maxBlockhashWindow+1)
		if err := worker.RecoverExpired(context.Background()); err != nil {
			t.Fatalf("recovery: %v", err)
		}
		f.makeClaimable(t)
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("second cycle: %v", err)
		}
	})
	got := f.scalar(t, `SELECT status || ' ' || (SELECT string_agg(intent.recent_blockhash || '@' ||
		intent.signed_at_block_height, ',' ORDER BY intent.signed_at_block_height) FROM solana_transaction_intents AS
		intent WHERE intent.withdrawal_id = w.id) FROM withdrawals AS w WHERE id = ?`, f.withdrawalID)
	if want := "broadcast " + testBlockhash + "@100000," + second + "@100151"; got != want || len(node.sent) != 2 {
		t.Fatalf("after the scanner read height 100151: %s with %d transfers, want %s with 2", got, len(node.sent),
			want)
	}
}
