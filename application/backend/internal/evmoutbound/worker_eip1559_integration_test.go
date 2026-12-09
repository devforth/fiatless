package evmoutbound

import (
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
)

const eip1559TestGasLimit = uint64(21_000)

func TestWorkerEIP1559BuildsRoundedDynamicFees(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	node := eip1559RoundingNode()
	seedNonceCursor(t, fixture, node.nonce)
	policy := eip1559RoundingPolicy()

	if err := workerWithEIP1559Policy(t, fixture, node, policy).ProcessNext(t.Context()); err != nil {
		t.Fatalf("process EIP-1559 withdrawal: %v", err)
	}
	if len(node.sent) != 1 {
		t.Fatalf("EIP-1559 sends = %d, want 1", len(node.sent))
	}

	var transaction types.Transaction
	if err := transaction.UnmarshalBinary(node.sent[0]); err != nil {
		t.Fatalf("decode EIP-1559 transaction: %v", err)
	}
	wantTip := big.NewInt(127)  // ceil(101 * 12501 / 10000)
	wantBase := big.NewInt(102) // ceil(101 * 10001 / 10000)
	wantFeeCap := new(big.Int).Add(new(big.Int).Set(wantBase), wantTip)
	if transaction.Type() != types.DynamicFeeTxType ||
		transaction.GasTipCap().Cmp(wantTip) != 0 ||
		transaction.GasFeeCap().Cmp(wantFeeCap) != 0 ||
		transaction.Gas() != eip1559TestGasLimit {
		t.Fatalf("dynamic fee transaction type/tip/cap/gas = %d/%s/%s/%d, want %d/%s/%s/%d",
			transaction.Type(), transaction.GasTipCap(), transaction.GasFeeCap(), transaction.Gas(),
			types.DynamicFeeTxType, wantTip, wantFeeCap, eip1559TestGasLimit)
	}
	gotBase := new(big.Int).Sub(transaction.GasFeeCap(), transaction.GasTipCap())
	if gotBase.Cmp(wantBase) != 0 {
		t.Fatalf("rounded base-fee component = %s, want %s", gotBase, wantBase)
	}
}

func TestWorkerEIP1559RejectsCapsBeforeSend(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		maxPerGas int64
		maxTotal  int64
	}{
		{name: "per gas", maxPerGas: 228, maxTotal: 4_809_000},
		{name: "total", maxPerGas: 229, maxTotal: 4_808_999},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := seedPreparationFixture(t)
			withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1")
			fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
			node := eip1559RoundingNode()
			seedNonceCursor(t, fixture, node.nonce)
			policy := eip1559RoundingPolicy()
			policy.MaximumFeePerGasAtomic = big.NewInt(test.maxPerGas)
			policy.MaximumTotalFeeAtomic = big.NewInt(test.maxTotal)

			if err := workerWithEIP1559Policy(t, fixture, node, policy).ProcessNext(t.Context()); err != nil {
				t.Fatalf("process capped EIP-1559 withdrawal: %v", err)
			}
			if len(node.calls) != 1 {
				t.Fatalf("gas estimates = %d, want 1", len(node.calls))
			}
			if len(node.sent) != 0 {
				t.Fatal("fee-capped EIP-1559 withdrawal reached network send")
			}
			if got := count(t, fixture, &SignedTransactionIntent{}, "withdrawal_id = ?", withdrawalID); got != 0 {
				t.Fatalf("signed intents = %d, want 0", got)
			}
			if got := count(t, fixture, &WithdrawalReservation{}, "withdrawal_id = ?", withdrawalID); got != 0 {
				t.Fatalf("reservations = %d, want 0", got)
			}

			// A price past the ceiling is back-pressure: requeued with its attempt refunded.
			var withdrawal models.Withdrawal
			if err := fixture.db.First(&withdrawal, "id = ?", withdrawalID).Error; err != nil {
				t.Fatalf("load capped withdrawal: %v", err)
			}
			if withdrawal.Status != models.WithdrawalStatusQueued || withdrawal.AttemptCount != 0 {
				t.Fatalf("capped withdrawal state = %s/%d, want queued/0",
					withdrawal.Status, withdrawal.AttemptCount)
			}
		})
	}
}

func eip1559RoundingNode() *fakeOutboundNode {
	return &fakeOutboundNode{
		nonce: 9, gasPrice: big.NewInt(1), gasTip: big.NewInt(101),
		gasLimit: eip1559TestGasLimit,
		header:   &types.Header{Number: big.NewInt(100), BaseFee: big.NewInt(101)},
	}
}

func eip1559RoundingPolicy() NetworkPolicy {
	policy := testOutboundPolicy()
	policy.GasHeadroomBPS = 10_000
	policy.BaseFeeHeadroomBPS = 10_001
	policy.NormalFeeMultiplierBPS = 12_501
	policy.MaximumFeePerGasAtomic = big.NewInt(229)
	policy.MaximumTotalFeeAtomic = big.NewInt(4_809_000)
	return policy
}

func workerWithEIP1559Policy(
	t *testing.T,
	fixture preparationFixture,
	node NodeRPC,
	policy NetworkPolicy,
) *Worker {
	t.Helper()
	worker, err := newWorker(
		fixture.store,
		"evm-outbound-eip1559-test",
		2*time.Minute,
		time.Second,
		map[uuid.UUID]Network{
			fixture.blockchainID: {
				Provider: preparationProviderID,
				Node:     node,
				Signer:   testWallet(t, strings.Repeat("1", 64)),
				Policy:   policy,
			},
		},
	)
	if err != nil {
		t.Fatalf("new EIP-1559 worker: %v", err)
	}
	return worker
}
