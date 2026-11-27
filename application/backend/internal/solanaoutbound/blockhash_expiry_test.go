package solanaoutbound

import (
	"context"
	"errors"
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
// lastValidBlockHeight can still carry the transfer, and a rewind can replace it until 32 more lie above it.
func TestTheSchemaRequeuesABroadcastPayoutOnlyOnceTheBlockPastItsExpiryIsBelowTheDeepestRewind(t *testing.T) {
	f := newFixture(t)
	f.accepted(t, 100_000, 100_100)
	requeue := func() error {
		return f.db.Exec(`
			UPDATE withdrawals
			   SET status = 'queued', next_attempt_at = clock_timestamp(),
			       tx_hash = NULL, broadcast_at = NULL, updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'broadcast'`, f.withdrawalID).Error
	}
	f.recordIngestedHeight(t, 100_100+rewindMargin)
	assertPostgresRefusal(t, requeue(), "23514", "invalid withdrawal status transition broadcast -> queued")
	f.recordIngestedHeight(t, 100_101+rewindMargin)
	if err := outbound.ReleaseHolds(f.db, f.withdrawalID, "test", "blockhash_expired_without_inclusion"); err != nil {
		t.Fatalf("release the holds: %v", err)
	}
	if err := requeue(); err != nil {
		t.Fatalf("a requeue with the block past the expiry %d blocks deep = %v, want it admitted", rewindMargin, err)
	}
}

// Codex R01: once the scanner has read all 151 blocks past the blockhash's own with the transfer absent, and the deepest
// rewind it follows on top, the payout signs again at once, never parked until a later height a node might name.
func TestAPayoutIsSignedAgainOnceTheScannerReadsPastItsExpiry(t *testing.T) {
	f := newFixture(t)
	node := &withholdingNode{treasuryNode: &treasuryNode{treasury: fundedTreasury}}
	var second string
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("first cycle: %v", err)
		}
		second = f.advanceScanner(t, scannedHeight+maxBlockhashWindow+1+rewindMargin)
		if err := worker.RecoverExpired(context.Background()); err != nil {
			t.Fatalf("recovery: %v", err)
		}
		f.makeClaimable(t)
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("second cycle: %v", err)
		}
	})
	got := f.scalar(t, `SELECT status || ' ' || (SELECT string_agg((signed.protocol_identity ->> 'recent_blockhash') ||
		'@' || intent.signed_at_block_height, ',' ORDER BY intent.signed_at_block_height) FROM solana_transaction_intents AS
		intent JOIN signed_transaction_intents AS signed ON signed.id = intent.signed_transaction_intent_id
		WHERE intent.withdrawal_id = w.id) FROM withdrawals AS w WHERE id = ?`, f.withdrawalID)
	if want := "broadcast " + testBlockhash + "@100000," + second + "@100183"; got != want || len(node.sent) != 2 {
		t.Fatalf("after the scanner read height 100183: %s with %d transfers, want %s with 2", got, len(node.sent),
			want)
	}
	if blocks := f.scalar(t, `SELECT count(*) FROM chain_blocks WHERE blockchain_id = ? AND status = 'canonical'
		AND (metadata->>'block_height')::bigint > ?`, f.blockchainID, scannedHeight); blocks != "183" {
		t.Fatalf("the scanner read %s blocks past the blockhash's own, want every one of the 183", blocks)
	}
}

// The transfer lands in the last block it can, the 151st past its blockhash's: the scanner records it there and the
// payout is adopted as landed, never signed again.
func TestATransferInTheLastBlockItCanLandInIsAdoptedNotSignedAgain(t *testing.T) {
	f := newFixture(t)
	node := &withholdingNode{treasuryNode: &treasuryNode{treasury: fundedTreasury}}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("first cycle: %v", err)
		}
		f.advanceScanner(t, scannedHeight+maxBlockhashWindow+1)
		f.observeInclusion(t, f.scalar(t, `SELECT tx_hash FROM signed_transaction_intents WHERE withdrawal_id = ?`,
			f.withdrawalID), testFee)
		f.advanceScanner(t, scannedHeight+maxBlockhashWindow+1+rewindMargin)
		if err := worker.RecoverExpired(context.Background()); err != nil {
			t.Fatalf("recovery: %v", err)
		}
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("the next cycle: %v", err)
		}
	})
	if got := f.status(t); got != "broadcast" || len(node.sent) != 1 {
		t.Fatalf("a transfer that landed in block 100151 left the payout %s with %d transfers, want broadcast with 1",
			got, len(node.sent))
	}
}

// Codex R05: a failure is the end of the payout, so it must not rest on a block the scanner can still rewind: with
// its attempts spent, the payout fails only once 32 blocks lie above the block past its expiry.
func TestAnExhaustedPayoutFailsOnlyOnceTheBlockPastItsExpiryIsBelowTheDeepestRewind(t *testing.T) {
	f := newFixture(t)
	f.accepted(t, 100_000, 100_150)
	f.spendAttempts(t)
	for _, height := range []uint64{100_151, 100_150 + rewindMargin} {
		if err := f.recover(t, height, height); !errors.Is(err, ErrStillLive) {
			t.Fatalf("recovery at height %d = %v, want the payout held", height, err)
		}
		if got := f.status(t) + "/" + f.activeHolds(t); got != "broadcast/2" {
			t.Fatalf("at height %d the payout is %s (status/active holds), want broadcast/2", height, got)
		}
	}
	if err := f.recover(t, 100_151+rewindMargin, 100_151+rewindMargin); err != nil {
		t.Fatalf("recovery %d blocks past the expiry: %v", 1+rewindMargin, err)
	}
	if got := f.scalar(t, `SELECT status || ' ' || failure_code FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "failed attempts_exhausted" {
		t.Fatalf("the payout is %s, want failed attempts_exhausted", got)
	}
}
