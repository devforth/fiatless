package evmoutbound

import (
	"context"
	"errors"
	"math/big"

	"fiatless/internal/models"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/core/types"
)

// TransferFeeQuoteRPC is the read-only provider quote boundary used after gas
// usage has been established for one transaction shape.
type TransferFeeQuoteRPC interface {
	SuggestGasPrice(context.Context) (*big.Int, error)
	SuggestGasTipCap(context.Context) (*big.Int, error)
}

// TransferFeeRPC is the read-only node boundary needed to estimate and price
// one ordinary outbound EVM call.
type TransferFeeRPC interface {
	TransferFeeQuoteRPC
	EstimateGas(context.Context, ethereum.CallMsg) (uint64, error)
}

// TransferFeeEstimate is the exact capped fee envelope produced by
// NetworkPolicy for one transaction shape.
type TransferFeeEstimate struct {
	ObservedBlockPosition int64
	GasLimit              uint64
	LegacyGasPrice        *big.Int
	MaxPriorityFeePerGas  *big.Int
	MaxFeePerGas          *big.Int
	MaximumFeeAtomic      *big.Int
}

// TransferFeeQuote is one provider price observation. It is intentionally
// separate from hash-bound execution gas: standard EVM suggestion RPCs do not
// accept a historical block selector.
type TransferFeeQuote struct {
	LegacyGasPrice       *big.Int
	MaxPriorityFeePerGas *big.Int
}

// EstimateTransferFee applies the same gas headroom, fee multipliers, and
// configured caps used by the withdrawal worker. It performs read-only RPCs.
func EstimateTransferFee(
	ctx context.Context,
	node TransferFeeRPC,
	policy NetworkPolicy,
	feePolicy models.WithdrawalFeePolicy,
	call ethereum.CallMsg,
	header *types.Header,
) (TransferFeeEstimate, error) {
	if ctx == nil || node == nil || policy.Validate() != nil ||
		header == nil || header.Number == nil || header.Number.Sign() < 0 ||
		!header.Number.IsInt64() {
		return TransferFeeEstimate{}, errors.New("invalid EVM fee-estimation request")
	}
	estimatedGas, err := node.EstimateGas(ctx, call)
	if err != nil {
		return TransferFeeEstimate{}, err
	}
	return PriceTransferFee(ctx, node, policy, feePolicy, estimatedGas, header)
}

// PriceTransferFee applies the approved fee policy to an already-observed gas
// estimate. This lets canonical planners bind execution gas to an exact block
// hash while preserving the ordinary outbound worker's estimation behavior.
func PriceTransferFee(
	ctx context.Context,
	node TransferFeeQuoteRPC,
	policy NetworkPolicy,
	feePolicy models.WithdrawalFeePolicy,
	estimatedGas uint64,
	header *types.Header,
) (TransferFeeEstimate, error) {
	if ctx == nil || node == nil || policy.Validate() != nil ||
		header == nil || header.Number == nil || header.Number.Sign() < 0 ||
		!header.Number.IsInt64() {
		return TransferFeeEstimate{}, errors.New("invalid EVM fee-pricing request")
	}
	if _, err := policy.gasLimit(estimatedGas); err != nil {
		return TransferFeeEstimate{}, err
	}
	if _, err := policy.multiplier(feePolicy); err != nil {
		return TransferFeeEstimate{}, err
	}
	quote, err := ObserveTransferFeeQuote(ctx, node, header)
	if err != nil {
		return TransferFeeEstimate{}, err
	}
	return PriceTransferFeeFromQuote(policy, feePolicy, estimatedGas, header, quote)
}

// ObserveTransferFeeQuote reads exactly one legacy price or EIP-1559 tip quote
// for a validated header shape.
func ObserveTransferFeeQuote(
	ctx context.Context,
	node TransferFeeQuoteRPC,
	header *types.Header,
) (TransferFeeQuote, error) {
	if ctx == nil || node == nil || header == nil || header.Number == nil ||
		header.Number.Sign() < 0 || !header.Number.IsInt64() ||
		(header.BaseFee != nil && (header.BaseFee.Sign() < 0 || header.BaseFee.BitLen() > 256)) {
		return TransferFeeQuote{}, errors.New("invalid EVM fee-quote request")
	}
	if header.BaseFee == nil {
		gasPrice, err := node.SuggestGasPrice(ctx)
		if err != nil {
			return TransferFeeQuote{}, err
		}
		if !positiveUint256Value(gasPrice) {
			return TransferFeeQuote{}, errors.New("invalid EVM fee observation")
		}
		return TransferFeeQuote{LegacyGasPrice: new(big.Int).Set(gasPrice)}, nil
	}
	tip, err := node.SuggestGasTipCap(ctx)
	if err != nil {
		return TransferFeeQuote{}, err
	}
	if !positiveUint256Value(tip) {
		return TransferFeeQuote{}, errors.New("invalid EVM fee observation")
	}
	return TransferFeeQuote{MaxPriorityFeePerGas: new(big.Int).Set(tip)}, nil
}

// PriceTransferFeeFromQuote applies one immutable provider quote to one gas
// estimate. Callers may reuse the same quote for dependent transaction legs.
func PriceTransferFeeFromQuote(
	policy NetworkPolicy,
	feePolicy models.WithdrawalFeePolicy,
	estimatedGas uint64,
	header *types.Header,
	quote TransferFeeQuote,
) (TransferFeeEstimate, error) {
	if policy.Validate() != nil || header == nil || header.Number == nil ||
		header.Number.Sign() < 0 || !header.Number.IsInt64() {
		return TransferFeeEstimate{}, errors.New("invalid EVM fee-pricing request")
	}
	gasLimit, err := policy.gasLimit(estimatedGas)
	if err != nil {
		return TransferFeeEstimate{}, err
	}
	multiplier, err := policy.multiplier(feePolicy)
	if err != nil {
		return TransferFeeEstimate{}, err
	}
	estimate := TransferFeeEstimate{
		ObservedBlockPosition: header.Number.Int64(),
		GasLimit:              gasLimit,
	}
	if header.BaseFee == nil {
		if quote.MaxPriorityFeePerGas != nil || !positiveUint256Value(quote.LegacyGasPrice) {
			return TransferFeeEstimate{}, errors.New("invalid legacy EVM fee quote")
		}
		estimate.LegacyGasPrice, err = policy.fee(quote.LegacyGasPrice, multiplier)
		if err != nil {
			return TransferFeeEstimate{}, err
		}
		estimate.MaximumFeeAtomic = new(big.Int).Mul(
			new(big.Int).SetUint64(gasLimit), estimate.LegacyGasPrice,
		)
		if err := policy.validateTotalFee(gasLimit, estimate.LegacyGasPrice); err != nil {
			return TransferFeeEstimate{}, err
		}
		return estimate, nil
	}
	if header.BaseFee.Sign() < 0 || header.BaseFee.BitLen() > 256 ||
		quote.LegacyGasPrice != nil || !positiveUint256Value(quote.MaxPriorityFeePerGas) {
		return TransferFeeEstimate{}, errors.New("invalid EVM base fee observation")
	}
	estimate.MaxPriorityFeePerGas, err = policy.fee(quote.MaxPriorityFeePerGas, multiplier)
	if err != nil {
		return TransferFeeEstimate{}, err
	}
	baseFeeCap := scaleBigIntCeiling(header.BaseFee, policy.BaseFeeHeadroomBPS)
	estimate.MaxFeePerGas = new(big.Int).Add(baseFeeCap, estimate.MaxPriorityFeePerGas)
	if !positiveUint256Value(estimate.MaxFeePerGas) ||
		estimate.MaxFeePerGas.Cmp(policy.MaximumFeePerGasAtomic) > 0 {
		return TransferFeeEstimate{}, errors.New("EVM maximum fee per gas exceeds configured ceiling")
	}
	estimate.MaximumFeeAtomic = new(big.Int).Mul(
		new(big.Int).SetUint64(gasLimit), estimate.MaxFeePerGas,
	)
	if err := policy.validateTotalFee(gasLimit, estimate.MaxFeePerGas); err != nil {
		return TransferFeeEstimate{}, err
	}
	return estimate, nil
}
