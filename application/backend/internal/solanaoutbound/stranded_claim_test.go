package solanaoutbound

import (
	"context"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
)

// A deploy or an OOM kill between the claim and the signing: no intent, no holds, and a fence no one else may take.
func TestASolanaClaimWhoseWorkerDiedBeforeSigningIsRequeuedAndPaid(t *testing.T) {
	f := newFixture(t)
	if _, err := f.store.Claim(context.Background(), "solana-worker-that-died",
		[]uuid.UUID{f.blockchainID}, time.Second); err != nil {
		t.Fatalf("claim: %v", err)
	}
	mustExec(t, f.db, `SELECT pg_sleep(GREATEST(EXTRACT(EPOCH FROM lease_expires_at - clock_timestamp()) + 0.05, 0))
		FROM withdrawals WHERE id = ?`, f.withdrawalID)
	node := &treasuryNode{treasury: fundedTreasury}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.RecoverExpired(context.Background()); err != nil {
			t.Fatalf("recover: %v", err)
		}
		if got, want := f.scalar(t, `
			SELECT w.status || '/' || COALESCE(w.lease_owner, '-') || '/' || COALESCE(w.last_error, '-')
			    || '/' || w.attempt_count
			    || '/' || (SELECT count(*) FROM signed_transaction_intents i WHERE i.withdrawal_id = w.id)
			    || '/' || (SELECT count(*) FROM withdrawal_reservations r WHERE r.withdrawal_id = w.id)
			  FROM withdrawals AS w WHERE w.id = ?`, f.withdrawalID),
			"queued/-/"+outbound.StrandedClaimCode+"/1/0/0"; got != want {
			t.Fatalf("a dead worker's claim after recovery = %s, want %s", got, want)
		}
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("pay the requeued payout: %v", err)
		}
	})
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast/2" || node.sent != 1 {
		t.Fatalf("the requeued payout is %s after %d sends, want broadcast/2 after 1", got, node.sent)
	}
}
