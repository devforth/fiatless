package solanaoutbound

import (
	"context"
	"testing"
)

// The scanner rewinds up to 32 blocks, so the block past a blockhash's expiry proves its send absent only 32 blocks
// later (version 146); a second signing of the payout waits as long (version 154, R30F-SOL-SINGLE-SEND-FENCE).
func TestASecondSolanaIntentWaitsOutTheDeepestRewindPastTheFirstsExpiry(t *testing.T) {
	const lastValid = 100_100
	for height, admitted := range map[uint64]bool{lastValid + 1: false, lastValid + 32: false, lastValid + 33: true} {
		f := newFixture(t)
		f.held(t, 100_000, lastValid)
		f.requeueBehindTheGuards(t)
		execution := f.claim(t)
		_, err := f.store.PrepareSignedTransaction(
			context.Background(), execution.Lease, f.signer, f.request(height, height+100))
		if !admitted {
			assertPostgresRefusal(t, err, "55000", "whose blockhash is still valid")
			continue
		}
		if err != nil {
			t.Fatalf("a second intent at height %d = %v, want it admitted past the deepest rewind", height, err)
		}
	}
}
