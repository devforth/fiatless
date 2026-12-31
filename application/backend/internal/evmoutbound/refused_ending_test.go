package evmoutbound

import (
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
)

// A reorg takes the failed transaction of a payout under each settlement of it, so the schema refuses to end it: another
// network's payouts go on, and it is set aside for an operator. Its own network's wait behind it, as behind any sent
// payout, and go once the chain holds its failure.
func TestAnEVMPayoutTheSchemaRefusesToFailStopsNoOtherNetwork(t *testing.T) {
	t.Parallel()
	fixture, prepared := seedPreparedReconciliationBase(t)
	seedCanonicalSettlementFixtureFrom(t, broadcastFixture{db: fixture.db, store: fixture.store, prepared: prepared},
		models.ChainTransactionStateConfirmed, false, false, true, fixture.signerAddress, settlementFeeAmount,
		settlementFeeAtomic)
	next := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "2")
	other := seedPreparationNetwork(t, fixture.db, "8454")
	fundPreparationAccount(t, other, other.nativeAssetID, "5")
	elsewhere := createPreparationWithdrawal(t, other, other.nativeAssetID, "1")
	stop := testutil.ReorgAsThePayoutFails(t, fixture.db, prepared.WithdrawalID)
	node := func(nonce uint64) *fakeOutboundNode {
		return &fakeOutboundNode{nonce: nonce, canonicalNonce: nonce, gasPrice: big.NewInt(1_000_000_000),
			header: &types.Header{Number: big.NewInt(1), BaseFee: big.NewInt(1)}}
	}
	nodes := map[uuid.UUID]NodeRPC{fixture.blockchainID: node(prepared.Nonce + 1), other.blockchainID: node(0)}
	asRuntime(t, fixture, nodes, func(worker *Worker) {
		for range quarantine.Threshold {
			testutil.RequireRefusal(t, worker.SettleNext(t.Context()), "23514", "payout_failed_on_chain", "end the payout")
			cycle(t, worker, 1)
		}
		if err := worker.SettleNext(t.Context()); err != nil {
			t.Fatalf("the pass after it was set aside = %v, want nothing to settle", err)
		}
		if got := payoutState(t, fixture, prepared.WithdrawalID) + " " + testutil.SetAsideState(t, fixture.db,
			quarantine.Payout, prepared.WithdrawalID); got != "broadcast/1/settlement_refused/1/2 operator_attention/5/"+
			"settlement_refused SQLSTATE 23514 payout_failed_on_chain" {
			t.Fatalf("the refused payout is %s", got)
		}
		if got := payoutState(t, fixture, elsewhere) + " " + payoutState(t, fixture, next); got !=
			"broadcast/1/-/1/2 queued/0/-/0/0" {
			t.Fatalf("the other network's payout and the one behind it are %s, want the first sent", got)
		}
		stop()
		testutil.ReturnSetAside(t, fixture.db, prepared.WithdrawalID)
		if err := worker.SettleNext(t.Context()); err != nil {
			t.Fatalf("settle it once the chain holds its failure: %v", err)
		}
		cycle(t, worker, 1)
	})
	if got := payoutState(t, fixture, next); got != "broadcast/1/-/1/2" {
		t.Fatalf("the payout behind it is %s, want sent", got)
	}
}
