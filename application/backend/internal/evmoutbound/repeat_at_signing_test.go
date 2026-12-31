package evmoutbound

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum"
	"github.com/google/uuid"
)

// A reorg takes the first payout's failure between the claim of its repeat and the signature: the repeat is not signed,
// spends one attempt and waits for a person, and the payout behind it goes out.
func TestAnEVMRepeatHeldAfterItsClaimIsNotSignedAndTheNextOneGoes(t *testing.T) {
	t.Parallel()
	fixture, prepared, signed := evictedPayoutFixture(t)
	landing := canonicalSettlementFixture{
		broadcast:   broadcastFixture{db: fixture.db, store: fixture.store, prepared: prepared},
		transaction: settleLandedPayout(t, fixture, prepared, false),
	}
	repeat := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	next := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "2")
	node := treasuryNonceNode(signed, signed.Nonce()+1)
	node.refuse = func(ethereum.CallMsg) error {
		node.refuse, node.nonce, node.canonicalNonce = nil, signed.Nonce(), signed.Nonce()
		reverseCanonicalOutbound(t, landing, "reorg")
		return nil
	}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		cycle(t, worker, 1)
		opstest.RequireWaitsForAPerson(t, fixture.db, repeat, "queued/1/prepare_failed/0/0")
		testutil.MustExec(t, fixture.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, repeat)
		cycle(t, worker, 3)
	})
	opstest.RequireWaitsForAPerson(t, fixture.db, repeat, "queued/1/prepare_failed/0/0")
	if got := payoutState(t, fixture, next); got != "broadcast/1/-/1/2" || len(node.sent) != 1 {
		t.Fatalf("the payout behind it is %s after %d sends, want it broadcast by the one send", got, len(node.sent))
	}
}
