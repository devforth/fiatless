package evmoutbound

import (
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
)

// A payment someone sent by hand ends the payout it paid: one that never signed at once, one that signed once another
// transaction is proven to hold its nonce, wherever the lane or a reorg left it.
func TestAPaymentByHandEndsAnEVMPayout(t *testing.T) {
	t.Parallel()
	check := func(t *testing.T, fixture preparationFixture, withdrawalID uuid.UUID, dies func()) {
		t.Helper()
		confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
		paying := testutil.RecordPaymentByHand(t, fixture.db, withdrawalID, "0x"+strings.Repeat("ab", 32), 900, 21_000, 0)
		opstest.EndsOnATransferByHand(t, fixture.db, withdrawalID, paying, dies)
	}
	nonceTaken := func(t *testing.T, fixture preparationFixture, signed *types.Transaction, ticks int) func() {
		return func() {
			reconcilePayouts(t, fixture, consumedNonceNode(signed), ticks)
			sinkProofs(t, fixture.db, fixture.blockchainID)
		}
	}
	t.Run("never signed", func(t *testing.T) {
		t.Parallel()
		fixture := seedPreparationFixture(t)
		check(t, fixture, createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25"), nil)
	})
	for name, drive := range stuckPayouts() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stuck := drive(t)
			signed := reconciliationTestTransaction(t, stuck.prepared.SignedTransactionBytes())
			check(t, stuck.fixture, stuck.prepared.WithdrawalID, nonceTaken(t, stuck.fixture, signed, stuck.ticks))
		})
	}
	t.Run("confirming on a transaction a reorg took", func(t *testing.T) {
		t.Parallel()
		fixture, prepared, signed := evictedPayoutFixture(t)
		landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, prepared.TxHash, "detected")
		linkPayout(t, fixture)
		reorgOutPayout(t, fixture.db, fixture.blockchainID, prepared.TxHash)
		check(t, fixture, prepared.WithdrawalID, nonceTaken(t, fixture, signed, 2))
	})
}
