package evmoutbound

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/core/types"
)

type transferFeeNodeStub struct {
	gasEstimate uint64
	gasPrice    *big.Int
	gasTip      *big.Int
	estimateErr error
	gasPriceErr error
	gasTipErr   error
	estimateN   int
	gasPriceN   int
	gasTipN     int
}

func (node *transferFeeNodeStub) EstimateGas(context.Context, ethereum.CallMsg) (uint64, error) {
	node.estimateN++
	return node.gasEstimate, node.estimateErr
}

func (node *transferFeeNodeStub) SuggestGasPrice(context.Context) (*big.Int, error) {
	node.gasPriceN++
	if node.gasPrice == nil {
		return nil, node.gasPriceErr
	}
	return new(big.Int).Set(node.gasPrice), node.gasPriceErr
}

func (node *transferFeeNodeStub) SuggestGasTipCap(context.Context) (*big.Int, error) {
	node.gasTipN++
	if node.gasTip == nil {
		return nil, node.gasTipErr
	}
	return new(big.Int).Set(node.gasTip), node.gasTipErr
}

func transferFeePolicy() NetworkPolicy {
	return NetworkPolicy{
		GasHeadroomBPS: 12_000, BaseFeeHeadroomBPS: 12_501,
		SlowFeeMultiplierBPS: 10_000, NormalFeeMultiplierBPS: 12_500,
		FastFeeMultiplierBPS: 15_001, MaximumGasLimit: 500_000,
		MaximumFeePerGasAtomic: big.NewInt(10_000),
		MaximumTotalFeeAtomic:  big.NewInt(1_000_000_000),
	}
}

func TestEstimateTransferFeeLegacyExactRoundingAndCaps(t *testing.T) {
	t.Parallel()
	policy := transferFeePolicy()
	policy.MaximumFeePerGasAtomic = big.NewInt(1_252)
	policy.MaximumTotalFeeAtomic = big.NewInt(31_552_904)
	node := &transferFeeNodeStub{gasEstimate: 21_001, gasPrice: big.NewInt(1_001)}
	estimate, err := EstimateTransferFee(
		t.Context(), node, policy, models.WithdrawalFeePolicyNormal,
		ethereum.CallMsg{}, &types.Header{Number: big.NewInt(17)},
	)
	if err != nil {
		t.Fatalf("estimate legacy transfer fee: %v", err)
	}
	if estimate.ObservedBlockPosition != 17 || estimate.GasLimit != 25_202 {
		t.Fatalf("legacy position/gas = %d/%d, want 17/25202", estimate.ObservedBlockPosition, estimate.GasLimit)
	}
	if estimate.LegacyGasPrice == nil || estimate.LegacyGasPrice.Cmp(big.NewInt(1_252)) != 0 {
		t.Fatalf("legacy gas price = %v, want 1252", estimate.LegacyGasPrice)
	}
	if estimate.MaxPriorityFeePerGas != nil || estimate.MaxFeePerGas != nil {
		t.Fatalf("legacy estimate contains EIP-1559 prices: tip=%v cap=%v", estimate.MaxPriorityFeePerGas, estimate.MaxFeePerGas)
	}
	wantMaximum := new(big.Int).Mul(
		new(big.Int).SetUint64(estimate.GasLimit), estimate.LegacyGasPrice,
	)
	if estimate.MaximumFeeAtomic == nil || estimate.MaximumFeeAtomic.Cmp(wantMaximum) != 0 {
		t.Fatalf("legacy maximum fee = %v, want gas limit * gas price = %v", estimate.MaximumFeeAtomic, wantMaximum)
	}
	if node.estimateN != 1 || node.gasPriceN != 1 || node.gasTipN != 0 {
		t.Fatalf("legacy RPC calls = estimate:%d price:%d tip:%d, want 1/1/0", node.estimateN, node.gasPriceN, node.gasTipN)
	}

	for _, test := range []struct {
		name   string
		mutate func(*NetworkPolicy)
		want   string
		over   error
	}{
		{
			name:   "gas limit",
			mutate: func(p *NetworkPolicy) { p.MaximumGasLimit = 25_201 },
			want:   "EVM gas limit exceeds configured ceiling",
			over:   ErrFeeOverCeiling,
		},
		{
			name:   "price",
			mutate: func(p *NetworkPolicy) { p.MaximumFeePerGasAtomic = big.NewInt(1_251) },
			want:   "EVM fee per gas exceeds configured ceiling",
			over:   ErrGasPriceOverCeiling,
		},
		{
			name:   "total",
			mutate: func(p *NetworkPolicy) { p.MaximumTotalFeeAtomic = new(big.Int).Sub(wantMaximum, big.NewInt(1)) },
			want:   "EVM total fee exceeds configured ceiling",
			over:   ErrFeeOverCeiling,
		},
	} {
		t.Run(test.name+" cap", func(t *testing.T) {
			capped := policy.clone()
			test.mutate(&capped)
			_, err := EstimateTransferFee(
				t.Context(), &transferFeeNodeStub{gasEstimate: 21_001, gasPrice: big.NewInt(1_001)},
				capped, models.WithdrawalFeePolicyNormal, ethereum.CallMsg{},
				&types.Header{Number: big.NewInt(17)},
			)
			// The ceiling that refused must be the one the case lowered; any other means the estimate never reached it.
			if err == nil || !strings.Contains(err.Error(), test.want) || !onlyOver(err, test.over) {
				t.Fatalf("legacy %s cap: err = %v, want %q", test.name, err, test.want)
			}
		})
	}
}

// The transfer's own ceilings and the network's fee per gas are told apart: a sweep pass stops only on the latter.
func onlyOver(err, ceiling error) bool {
	return errors.Is(err, ceiling) && errors.Is(err, ErrFeeOverCeiling) != errors.Is(err, ErrGasPriceOverCeiling)
}

func TestEstimateTransferFeeEIP1559ExactRoundingAndCaps(t *testing.T) {
	t.Parallel()
	policy := transferFeePolicy()
	policy.GasHeadroomBPS = 11_001
	policy.MaximumFeePerGasAtomic = big.NewInt(1_406)
	policy.MaximumTotalFeeAtomic = big.NewInt(1_549_412)
	node := &transferFeeNodeStub{gasEstimate: 1_001, gasTip: big.NewInt(101)}
	estimate, err := EstimateTransferFee(
		t.Context(), node, policy, models.WithdrawalFeePolicyFast,
		ethereum.CallMsg{}, &types.Header{Number: big.NewInt(23), BaseFee: big.NewInt(1_003)},
	)
	if err != nil {
		t.Fatalf("estimate EIP-1559 transfer fee: %v", err)
	}
	if estimate.ObservedBlockPosition != 23 || estimate.GasLimit != 1_102 {
		t.Fatalf("EIP-1559 position/gas = %d/%d, want 23/1102", estimate.ObservedBlockPosition, estimate.GasLimit)
	}
	if estimate.LegacyGasPrice != nil {
		t.Fatalf("EIP-1559 estimate contains legacy price: %v", estimate.LegacyGasPrice)
	}
	if estimate.MaxPriorityFeePerGas == nil || estimate.MaxPriorityFeePerGas.Cmp(big.NewInt(152)) != 0 {
		t.Fatalf("EIP-1559 tip cap = %v, want 152", estimate.MaxPriorityFeePerGas)
	}
	if estimate.MaxFeePerGas == nil || estimate.MaxFeePerGas.Cmp(big.NewInt(1_406)) != 0 {
		t.Fatalf("EIP-1559 fee cap = %v, want 1406", estimate.MaxFeePerGas)
	}
	wantMaximum := new(big.Int).Mul(
		new(big.Int).SetUint64(estimate.GasLimit), estimate.MaxFeePerGas,
	)
	if estimate.MaximumFeeAtomic == nil || estimate.MaximumFeeAtomic.Cmp(wantMaximum) != 0 {
		t.Fatalf("EIP-1559 maximum fee = %v, want gas limit * max fee per gas = %v", estimate.MaximumFeeAtomic, wantMaximum)
	}
	if node.estimateN != 1 || node.gasPriceN != 0 || node.gasTipN != 1 {
		t.Fatalf("EIP-1559 RPC calls = estimate:%d price:%d tip:%d, want 1/0/1", node.estimateN, node.gasPriceN, node.gasTipN)
	}

	for _, test := range []struct {
		name   string
		mutate func(*NetworkPolicy)
		want   string
		over   error
	}{
		{
			name:   "price",
			mutate: func(p *NetworkPolicy) { p.MaximumFeePerGasAtomic = big.NewInt(1_405) },
			// Base-fee cap plus tip: the tip alone passes here, so a "fee per gas" refusal is the wrong arm.
			want: "EVM maximum fee per gas exceeds configured ceiling",
			over: ErrGasPriceOverCeiling,
		},
		{
			name:   "total",
			mutate: func(p *NetworkPolicy) { p.MaximumTotalFeeAtomic = new(big.Int).Sub(wantMaximum, big.NewInt(1)) },
			want:   "EVM total fee exceeds configured ceiling",
			over:   ErrFeeOverCeiling,
		},
	} {
		t.Run(test.name+" cap", func(t *testing.T) {
			capped := policy.clone()
			test.mutate(&capped)
			_, err := EstimateTransferFee(
				t.Context(), &transferFeeNodeStub{gasEstimate: 1_001, gasTip: big.NewInt(101)},
				capped, models.WithdrawalFeePolicyFast, ethereum.CallMsg{},
				&types.Header{Number: big.NewInt(23), BaseFee: big.NewInt(1_003)},
			)
			if err == nil || !strings.Contains(err.Error(), test.want) || !onlyOver(err, test.over) {
				t.Fatalf("EIP-1559 %s cap: err = %v, want %q", test.name, err, test.want)
			}
		})
	}
}

func TestEstimateTransferFeeRejectsInvalidHeaderPolicyAndFeePolicy(t *testing.T) {
	t.Parallel()
	validHeader := &types.Header{Number: big.NewInt(1)}
	tooLargePosition := new(big.Int).Lsh(big.NewInt(1), 63)
	const badRequest = "invalid EVM fee-estimation request"
	for _, test := range []struct {
		name      string
		header    *types.Header
		policy    NetworkPolicy
		feePolicy models.WithdrawalFeePolicy
		want      string
	}{
		{name: "nil header", policy: transferFeePolicy(), feePolicy: models.WithdrawalFeePolicyNormal, want: badRequest},
		{name: "nil block number", header: &types.Header{}, policy: transferFeePolicy(), feePolicy: models.WithdrawalFeePolicyNormal, want: badRequest},
		{name: "negative block number", header: &types.Header{Number: big.NewInt(-1)}, policy: transferFeePolicy(), feePolicy: models.WithdrawalFeePolicyNormal, want: badRequest},
		{name: "oversized block number", header: &types.Header{Number: tooLargePosition}, policy: transferFeePolicy(), feePolicy: models.WithdrawalFeePolicyNormal, want: badRequest},
		{name: "invalid policy", header: validHeader, policy: NetworkPolicy{}, feePolicy: models.WithdrawalFeePolicyNormal, want: badRequest},
		// Passes the request guard; only the multiplier lookup reads the fee policy.
		{name: "invalid fee policy", header: validHeader, policy: transferFeePolicy(), feePolicy: models.WithdrawalFeePolicy("turbo"), want: "invalid durable EVM fee policy"},
	} {
		t.Run(test.name, func(t *testing.T) {
			node := &transferFeeNodeStub{gasEstimate: 21_000, gasPrice: big.NewInt(1)}
			_, err := EstimateTransferFee(
				t.Context(), node, test.policy, test.feePolicy, ethereum.CallMsg{}, test.header,
			)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("%s: err = %v, want %q", test.name, err, test.want)
			}
		})
	}

	for _, baseFee := range []*big.Int{
		big.NewInt(-1),
		new(big.Int).Lsh(big.NewInt(1), 256),
	} {
		node := &transferFeeNodeStub{gasEstimate: 21_000, gasTip: big.NewInt(1)}
		_, err := EstimateTransferFee(
			t.Context(), node, transferFeePolicy(), models.WithdrawalFeePolicyNormal,
			ethereum.CallMsg{}, &types.Header{Number: big.NewInt(1), BaseFee: baseFee},
		)
		if err == nil || !strings.Contains(err.Error(), "invalid EVM fee-quote request") {
			t.Fatalf("base fee %v: err = %v, want the fee-quote refusal", baseFee, err)
		}
	}
}

func TestEstimateTransferFeePropagatesNodeErrors(t *testing.T) {
	t.Parallel()
	estimateErr := errors.New("estimate unavailable")
	gasPriceErr := errors.New("gas price unavailable")
	gasTipErr := errors.New("gas tip unavailable")
	for _, test := range []struct {
		name   string
		node   *transferFeeNodeStub
		header *types.Header
		want   error
	}{
		{
			name: "estimate gas", node: &transferFeeNodeStub{estimateErr: estimateErr},
			header: &types.Header{Number: big.NewInt(1)}, want: estimateErr,
		},
		{
			name:   "legacy gas price",
			node:   &transferFeeNodeStub{gasEstimate: 21_000, gasPriceErr: gasPriceErr},
			header: &types.Header{Number: big.NewInt(1)}, want: gasPriceErr,
		},
		{
			name:   "EIP-1559 gas tip",
			node:   &transferFeeNodeStub{gasEstimate: 21_000, gasTipErr: gasTipErr},
			header: &types.Header{Number: big.NewInt(1), BaseFee: big.NewInt(1)}, want: gasTipErr,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := EstimateTransferFee(
				t.Context(), test.node, transferFeePolicy(), models.WithdrawalFeePolicyNormal,
				ethereum.CallMsg{}, test.header,
			)
			if !errors.Is(err, test.want) {
				t.Fatalf("node error = %v, want %v", err, test.want)
			}
		})
	}
}

// A provider's rate limit is back-pressure even answered in JSON-RPC; the node's own answer, a revert naming a rate
// limit included, refuses the transfer.
func TestARateLimitedEstimateIsNoRefusal(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		answer  rpcAnswer
		refused bool
	}{
		{rpcAnswer{-32005, "daily request count exceeded, request rate limited"}, false},
		{rpcAnswer{-32007, "500/second request limit reached - reduce calls per second"}, false},
		{rpcAnswer{429, "Your app has exceeded its compute units per second capacity"}, false},
		{rpcAnswer{-32000, "Too Many Requests"}, false},
		{rpcAnswer{-32603, "internal error: upstream overloaded"}, false},
		{rpcAnswer{-32000, "header not found"}, false},
		{rpcAnswer{-32000, "exceeded the quota usage"}, false},
		{rpcAnswer{-32000, "capacity exceeded, try again later"}, false},
		{rpcAnswer{-32000, "gas required exceeds allowance (40000)"}, true},
		{rpcAnswer{-32015, "VM execution error."}, true},
		{rpcAnswer{3, "execution reverted: transfer rate limit"}, true},
		{rpcAnswer{-32000, "execution reverted: Too Many Requests"}, true},
		{rpcAnswer{-32603, "execution reverted: header not found"}, true},
		// Hardhat's and Ganache's reverts are -32603, which a lagging node also answers.
		{rpcAnswer{-32603, "Error: VM Exception while processing transaction: reverted with reason string 'x'"}, true},
		{rpcAnswer{-32603, "VM Exception while processing transaction: revert ERC20: transfer amount exceeds balance"},
			true},
		{rpcAnswer{-32603, "Transaction reverted without a reason string"}, true},
		{rpcAnswer{-32603, "request timed out"}, false},
		// An overloaded or lagging pool's own answers are back-pressure; only one saying the transfer cannot run
		// refuses it.
		{rpcAnswer{-32000, "execution aborted (timeout = 5s)"}, false},
		{rpcAnswer{-32000, "request timed out"}, false},
		{rpcAnswer{-32000, "missing trie node 5e4a6b0c (path ) state 0x5e4a6b0c is not available"}, false},
		{rpcAnswer{-32602, "invalid argument 0: json: cannot unmarshal hex string"}, false},
		{rpcAnswer{-32000, "insufficient funds for gas * price + value: balance 1, tx cost 2"}, true},
	} {
		_, err := EstimateTransferFee(t.Context(), &transferFeeNodeStub{estimateErr: test.answer},
			transferFeePolicy(), models.WithdrawalFeePolicyNormal, ethereum.CallMsg{},
			&types.Header{Number: big.NewInt(1)})
		if !errors.Is(err, test.answer) || errors.Is(err, ErrTransferRefused) != test.refused {
			t.Fatalf("%d %q gave %v, want refused %t", test.answer.code, test.answer.message, err, test.refused)
		}
	}
}

func TestTransferFeeQuoteCanPriceMultipleLegsWithOneProviderRead(t *testing.T) {
	t.Parallel()
	header := &types.Header{Number: big.NewInt(42), BaseFee: big.NewInt(100)}
	node := &transferFeeNodeStub{gasTip: big.NewInt(3)}
	quote, err := ObserveTransferFeeQuote(t.Context(), node, header)
	if err != nil {
		t.Fatal(err)
	}
	first, err := PriceTransferFeeFromQuote(
		transferFeePolicy(), models.WithdrawalFeePolicyNormal, 21_000, header, quote,
	)
	if err != nil {
		t.Fatal(err)
	}
	second, err := PriceTransferFeeFromQuote(
		transferFeePolicy(), models.WithdrawalFeePolicyNormal, 65_000, header, quote,
	)
	if err != nil {
		t.Fatal(err)
	}
	if node.estimateN != 0 || node.gasPriceN != 0 || node.gasTipN != 1 ||
		first.MaxPriorityFeePerGas.Cmp(second.MaxPriorityFeePerGas) != 0 ||
		first.MaxFeePerGas.Cmp(second.MaxFeePerGas) != 0 ||
		first.GasLimit == second.GasLimit || first.MaximumFeeAtomic.Cmp(second.MaximumFeeAtomic) == 0 {
		t.Fatalf("shared quote pricing = node:%+v first:%+v second:%+v", node, first, second)
	}
}
