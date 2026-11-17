package evmoutbound

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"fiatless/internal/models"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

type TransferFeeQuoteRPC interface {
	SuggestGasPrice(context.Context) (*big.Int, error)
	SuggestGasTipCap(context.Context) (*big.Int, error)
}

type TransferFeeRPC interface {
	TransferFeeQuoteRPC
	EstimateGas(context.Context, ethereum.CallMsg) (uint64, error)
}

// The node refused to run the transfer, or its gas is past the ceiling: unlike back-pressure, a retry cannot help.
var ErrTransferRefused = errors.New("EVM transfer refused")

type TransferFeeEstimate struct {
	ObservedBlockPosition int64
	GasLimit              uint64
	LegacyGasPrice        *big.Int
	MaxPriorityFeePerGas  *big.Int
	MaxFeePerGas          *big.Int
	MaximumFeeAtomic      *big.Int
}

// Separate from execution gas: EVM fee suggestion RPCs accept no historical block selector.
type TransferFeeQuote struct {
	LegacyGasPrice       *big.Int
	MaxPriorityFeePerGas *big.Int
}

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
	// A JSON-RPC error is the node's answer, unless it is its provider's rate limit; a 429 or a timeout never reaches one.
	if refusedEstimate(err) {
		return TransferFeeEstimate{}, fmt.Errorf("%w: %w", ErrTransferRefused, err)
	}
	if err != nil {
		return TransferFeeEstimate{}, err
	}
	if policy.tokenTransfer {
		newHolder := call
		newHolder.Data = NewHolderTransferData(call.Data)
		newHolderGas, err := node.EstimateGas(ctx, newHolder)
		switch {
		case err == nil:
			policy = policy.ForTokenTransfer(newHolderGas)
		// A token that refuses a new holder keeps the allowance alone.
		case IsTokenRefusal(err):
		case refusedEstimate(err):
			return TransferFeeEstimate{}, fmt.Errorf("%w: %w", ErrTransferRefused, err)
		default:
			return TransferFeeEstimate{}, err
		}
	}
	return PriceTransferFee(ctx, node, policy, feePolicy, estimatedGas, header)
}

// A provider limiting its rate answers in JSON-RPC too (EIP-1474's -32005, QuickNode's -32007, Alchemy's 429), and so
// does an overloaded or lagging node (-32603, "header not found"); a revert that names any of them is still the token's
// refusal.
func refusedEstimate(err error) bool {
	var answer gethrpc.Error
	if !errors.As(err, &answer) {
		return false
	}
	if IsTokenRefusal(err) {
		return true
	}
	switch answer.ErrorCode() {
	case -32005, -32007, -32603, 429:
		return false
	}
	message := strings.ToLower(answer.Error())
	for _, backPressure := range []string{
		"rate limit", "too many requests", "request limit", "header not found", "quota", "capacity",
	} {
		if strings.Contains(message, backPressure) {
			return false
		}
	}
	return true
}

// NewHolderTransferData is a transfer(address,uint256) call's data sent to a fresh address instead, which is how a
// recipient that empties its balance before the transfer lands is written. No zero byte, so it costs no less calldata.
func NewHolderTransferData(data []byte) []byte {
	data = bytes.Clone(data)
	if len(data) == 4+32+32 {
		recipient := data[4+12 : 4+32]
		_, _ = rand.Read(recipient)
		for index := range recipient {
			recipient[index] |= 1
		}
	}
	return data
}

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
		return TransferFeeEstimate{}, fmt.Errorf("%w: %w", ErrTransferRefused, err)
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
