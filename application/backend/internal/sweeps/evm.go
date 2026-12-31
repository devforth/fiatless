package sweeps

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
)

// The largest gas limit a bigint column holds.
const maxDatabaseGasLimit = uint64(1<<63 - 1)

var (
	ErrNativePlanNode        = errors.New("EVM native sweep planning node identity is invalid")
	ErrERC20PlanNode         = errors.New("EVM ERC-20 sweep planning node identity is invalid")
	ErrNativeObservationNode = errors.New("EVM native balance observation node identity is invalid")
	ErrERC20ObservationNode  = errors.New("EVM ERC-20 balance observation node identity is invalid")
	// Also refuses EIP-7702 delegated EOAs: their code is a delegation designator.
	ErrUnsupportedSweepAccount = errors.New("EVM sweep source or treasury is not code-free")
	// The address a held payment goes to reverts on the coin: a contract that takes none.
	ErrDestinationRefuses = errors.New("the destination refuses the EVM native transfer")
	// A false is refused: eth_call returns no logs that could show the transfer moved anything.
	ErrUnsupportedERC20TransferReturn = errors.New("EVM sweep ERC-20 transfer returned neither canonical ABI true nor nothing from a contract")
)

// Log-safe: Error() omits provider detail; errors.Is/As still reach the cause.
type NativePlanningRPCError struct{ Cause error }

func (e *NativePlanningRPCError) Error() string { return "EVM native sweep planning RPC failed" }

func (e *NativePlanningRPCError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

type ERC20PlanningRPCError struct{ Cause error }

func (e *ERC20PlanningRPCError) Error() string { return "EVM ERC-20 sweep planning RPC failed" }

func (e *ERC20PlanningRPCError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

type NativeObservationRPCError struct{ Cause error }

func (e *NativeObservationRPCError) Error() string {
	return "EVM native balance observation RPC failed"
}

func (e *NativeObservationRPCError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

type ERC20ObservationRPCError struct{ Cause error }

func (e *ERC20ObservationRPCError) Error() string {
	return "EVM ERC-20 balance observation RPC failed"
}

func (e *ERC20ObservationRPCError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// No pending nonce, signing or send: planning must not reach them.
type NativePlanningRPC interface {
	ChainID(context.Context) (*big.Int, error)
	CanonicalHeaderAtHash(context.Context, common.Hash, int64) (int64, *big.Int, error)
	CodeAtCanonicalHash(context.Context, common.Address, common.Hash) ([]byte, error)
	EstimateGasAtCanonicalHash(context.Context, ethereum.CallMsg, common.Hash) (uint64, error)
	evmoutbound.TransferFeeQuoteRPC
}

// Read-only on purpose: no pending nonce, signing, keys, holds or send.
type ERC20PlanningRPC interface {
	NativePlanningRPC
	CallAtCanonicalHash(context.Context, ethereum.CallMsg, common.Hash) ([]byte, error)
}

// What EVM pricing binds: the network its node must answer as, and the payout lane's fee ceilings.
type EVMNetwork struct {
	BlockchainID uuid.UUID
	ChainID      int64
	Policy       evmoutbound.NetworkPolicy
	FeePolicy    models.WithdrawalFeePolicy
	// Its legs also hold the L1 data fee the GasPriceOracle prices.
	OPStack bool
}

func (network EVMNetwork) identify(ctx context.Context, node NativePlanningRPC, rpc func(error) error, wrong error) error {
	return oncePerPass(ctx, network.BlockchainID, func() error {
		chainID, err := node.ChainID(ctx)
		if err != nil {
			return rpc(err)
		}
		if chainID == nil || !chainID.IsInt64() || chainID.Int64() != network.ChainID {
			return wrong
		}
		return nil
	})
}

func nativeRPC(err error) error { return &NativePlanningRPCError{Cause: err} }

func tokenRPC(err error) error { return &ERC20PlanningRPCError{Cause: err} }

// The canonical header the holding was read at, refused if the node places it elsewhere.
func canonicalHeader(
	ctx context.Context, node NativePlanningRPC, holding Holding, rpc func(error) error, wrong error,
) (*types.Header, *big.Int, error) {
	position, baseFee, err := node.CanonicalHeaderAtHash(
		ctx, common.HexToHash(strings.ToLower(holding.BlockHash)), holding.BlockPosition,
	)
	if err != nil {
		return nil, nil, rpc(err)
	}
	if position != holding.BlockPosition || position < 0 ||
		(baseFee != nil && (baseFee.Sign() < 0 || baseFee.BitLen() > 256)) {
		return nil, nil, wrong
	}
	header := &types.Header{Number: big.NewInt(position)}
	observedBaseFee := new(big.Int)
	if baseFee != nil {
		header.BaseFee = new(big.Int).Set(baseFee)
		observedBaseFee.Set(baseFee)
	}
	return header, observedBaseFee, nil
}

// A native sweep: the source pays its own transfer, so amount = ceiling - retain - the fee ceiling with its L1 fee.
func PriceEVMNative(
	ctx context.Context, node NativePlanningRPC, network EVMNetwork, holding Holding, now Clock,
) (Plan, error) {
	if !NeedsFee(holding.Ceiling, holding.Minimum, holding.Retain) {
		verdict, amount := Amount(holding.Ceiling, holding.Minimum, holding.Retain, nil)
		return Plan{Verdict: verdict, Amount: amount, MaxFee: new(big.Int)}, nil
	}
	if err := network.identify(ctx, node, nativeRPC, ErrNativePlanNode); err != nil {
		return Plan{}, err
	}
	header, baseFee, err := canonicalHeader(ctx, node, holding, nativeRPC, ErrNativePlanNode)
	if err != nil {
		return Plan{}, err
	}
	blockHash := strings.ToLower(holding.BlockHash)
	canonicalHash := common.HexToHash(blockHash)
	source, destination := common.HexToAddress(holding.Source), common.HexToAddress(holding.Destination)
	if err := RequireCodeFreeAccounts(ctx, node, canonicalHash, holding.ownAccounts()...); err != nil {
		if errors.Is(err, ErrUnsupportedSweepAccount) {
			return Plan{}, err
		}
		return Plan{}, nativeRPC(err)
	}
	// One wei fixes the transfer shape; the send-max amount is not known yet. A contract the shop named may take more gas
	// for the real value.
	value := big.NewInt(1)
	if holding.returned() {
		value = new(big.Int).Sub(holding.Ceiling, holding.Retain)
	}
	estimatedGas, err := node.EstimateGasAtCanonicalHash(ctx, ethereum.CallMsg{
		From: source, To: &destination, Value: value,
	}, canonicalHash)
	if holding.returned() && evmoutbound.IsTokenRefusal(err) {
		return Plan{}, ErrDestinationRefuses
	}
	if err != nil {
		return Plan{}, nativeRPC(err)
	}
	startedAt, err := now()
	if err != nil {
		return Plan{}, err
	}
	quote, err := evmoutbound.ObserveTransferFeeQuote(ctx, node, header)
	if err != nil {
		return Plan{}, nativeRPC(err)
	}
	estimate, err := evmoutbound.PriceTransferFeeFromQuote(
		network.Policy, network.FeePolicy, estimatedGas, header, quote,
	)
	if err != nil {
		return Plan{}, nativeRPC(err)
	}
	if estimate.GasLimit > maxDatabaseGasLimit || estimate.MaximumFeeAtomic == nil ||
		estimate.MaximumFeeAtomic.Sign() <= 0 || estimate.MaximumFeeAtomic.BitLen() > 256 {
		return Plan{}, ErrNativePlanNode
	}
	rollupFee, err := RollupFee(
		ctx, network.OPStack, node, network.Policy, source, canonicalHash, estimate.MaximumFeeAtomic,
	)
	if err != nil {
		return Plan{}, nativeRPC(err)
	}
	maxFee := new(big.Int).Add(estimate.MaximumFeeAtomic, rollupFee)
	verdict, amount := Amount(holding.Ceiling, holding.Minimum, holding.Retain, maxFee)
	return Plan{
		Verdict: verdict, Amount: amount, MaxFee: maxFee,
		Legs: []Leg{{
			Kind: LegTransfer, From: holding.Source, To: holding.Destination, Value: amount,
			MaxFee: maxFee, EVM: &estimate, RollupFee: rollupFee,
		}},
		Quote: &Quote{
			StartedAt: startedAt, BlockHash: blockHash,
			BlockPosition: estimate.ObservedBlockPosition, BaseFee: baseFee,
		},
	}, nil
}

// A token sweep: amount = token ceiling - retain; the source's native pays the token leg, and a treasury top-up
// covers what it lacks. One fee reading for both legs: two could yield an aggregate that funds neither.
func PriceERC20(
	ctx context.Context, node ERC20PlanningRPC, network EVMNetwork, holding Holding, now Clock,
) (Plan, error) {
	verdict, amount := Amount(holding.Ceiling, holding.Minimum, holding.Retain, nil)
	if verdict != VerdictTransfer {
		return Plan{Verdict: verdict, Amount: amount, MaxFee: new(big.Int)}, nil
	}
	if err := network.identify(ctx, node, tokenRPC, ErrERC20PlanNode); err != nil {
		return Plan{}, err
	}
	header, baseFee, err := canonicalHeader(ctx, node, holding, tokenRPC, ErrERC20PlanNode)
	if err != nil {
		return Plan{}, err
	}
	blockHash := strings.ToLower(holding.BlockHash)
	canonicalHash := common.HexToHash(blockHash)
	source, destination := common.HexToAddress(holding.Source), common.HexToAddress(holding.Destination)
	if err := RequireCodeFreeAccounts(ctx, node, canonicalHash, holding.ownAccounts()...); err != nil {
		if errors.Is(err, ErrUnsupportedSweepAccount) {
			return Plan{}, err
		}
		return Plan{}, tokenRPC(err)
	}
	tokenData, err := ERC20TransferData(destination, amount)
	if err != nil {
		return Plan{}, err
	}
	contract := common.HexToAddress(holding.Token)
	tokenCall := ethereum.CallMsg{From: source, To: &contract, Value: new(big.Int), Data: tokenData}
	callOutput, err := node.CallAtCanonicalHash(ctx, tokenCall, canonicalHash)
	if err != nil {
		return Plan{}, tokenRPC(err)
	}
	if err := RequireERC20TransferReturn(ctx, node, canonicalHash, contract, callOutput); err != nil {
		return Plan{}, err
	}
	tokenGas, err := node.EstimateGasAtCanonicalHash(ctx, tokenCall, canonicalHash)
	if err != nil {
		return Plan{}, tokenRPC(err)
	}
	// A destination emptied first is written as a new holder; a token refusing one keeps the allowance.
	newHolderCall := tokenCall
	newHolderCall.Data = evmoutbound.NewHolderTransferData(tokenData)
	newHolderGas, err := node.EstimateGasAtCanonicalHash(ctx, newHolderCall, canonicalHash)
	if evmoutbound.IsTokenRefusal(err) {
		newHolderGas, err = 0, nil
	}
	if err != nil {
		return Plan{}, tokenRPC(err)
	}
	startedAt, err := now()
	if err != nil {
		return Plan{}, err
	}
	quote, err := evmoutbound.ObserveTransferFeeQuote(ctx, node, header)
	if err != nil {
		return Plan{}, tokenRPC(err)
	}
	tokenFee, err := evmoutbound.PriceTransferFeeFromQuote(
		network.Policy.ForTokenTransfer(newHolderGas), network.FeePolicy, tokenGas, header, quote,
	)
	if err != nil {
		return Plan{}, tokenRPC(err)
	}
	if tokenFee.GasLimit > maxDatabaseGasLimit {
		return Plan{}, ErrERC20PlanNode
	}
	rollupFee, err := RollupFee(
		ctx, network.OPStack, node, network.Policy, source, canonicalHash, tokenFee.MaximumFeeAtomic,
	)
	if err != nil {
		return Plan{}, tokenRPC(err)
	}
	// The top-up must leave the source able to pay the token leg's L1 fee too.
	tokenMaximum := new(big.Int).Add(tokenFee.MaximumFeeAtomic, rollupFee)
	shortfall := TopUpShortfall(tokenMaximum, holding.NativeCeiling)
	plan := Plan{
		Verdict: verdict, Amount: amount, MaxFee: new(big.Int).Set(tokenMaximum),
		Quote: &Quote{StartedAt: startedAt, BlockHash: blockHash, BlockPosition: header.Number.Int64(), BaseFee: baseFee},
	}
	if shortfall.Sign() > 0 {
		topUpGas, err := node.EstimateGasAtCanonicalHash(ctx, ethereum.CallMsg{
			From: common.HexToAddress(holding.Treasury), To: &source, Value: new(big.Int).Set(shortfall),
		}, canonicalHash)
		if err != nil {
			return Plan{}, tokenRPC(err)
		}
		topUpFee, err := evmoutbound.PriceTransferFeeFromQuote(
			network.Policy, network.FeePolicy, topUpGas, header, quote,
		)
		if err != nil {
			return Plan{}, tokenRPC(err)
		}
		if topUpFee.GasLimit > maxDatabaseGasLimit {
			return Plan{}, ErrERC20PlanNode
		}
		topUpMaximum := new(big.Int).Add(topUpFee.MaximumFeeAtomic, rollupFee)
		if topUpMaximum.Cmp(network.Policy.MaximumTotalFeeAtomic) > 0 {
			return Plan{}, tokenRPC(fmt.Errorf("EVM total fee with its L1 data fee %w", evmoutbound.ErrFeeOverCeiling))
		}
		plan.Legs = append(plan.Legs, Leg{
			Kind: LegGasTopUp, From: holding.Treasury, To: holding.Source, Value: shortfall,
			MaxFee: topUpMaximum, EVM: &topUpFee, RollupFee: rollupFee,
		})
		plan.MaxFee.Add(plan.MaxFee, topUpMaximum)
	}
	if plan.MaxFee.Sign() <= 0 || plan.MaxFee.BitLen() > 256 {
		return Plan{}, ErrERC20PlanNode
	}
	plan.Legs = append(plan.Legs, Leg{
		Kind: LegTransfer, From: holding.Source, To: holding.Token, Value: new(big.Int), Data: tokenData,
		MaxFee: tokenMaximum, EVM: &tokenFee, RollupFee: rollupFee,
	})
	return plan, nil
}

// The accounts of ours that must hold no code: the source, and the treasury that receives a sweep. The address a held
// payment goes to may be a contract.
func (holding Holding) ownAccounts() []common.Address {
	accounts := []common.Address{common.HexToAddress(holding.Source)}
	if !holding.returned() {
		accounts = append(accounts, common.HexToAddress(holding.Treasury))
	}
	return accounts
}

type canonicalCaller interface {
	CallAtCanonicalHash(context.Context, ethereum.CallMsg, common.Hash) ([]byte, error)
}

// The L1 fee ceiling at the planning block, zero off OP-stack; each leg's gas plus it stays within the total ceiling.
func RollupFee(
	ctx context.Context, opStack bool, node any, policy evmoutbound.NetworkPolicy,
	from common.Address, block common.Hash, gasMaximums ...*big.Int,
) (*big.Int, error) {
	if !opStack {
		return new(big.Int), nil
	}
	caller, ok := node.(canonicalCaller)
	if !ok {
		return nil, errors.New("the planning node cannot call the GasPriceOracle")
	}
	oracle := chainevm.GasPriceOracleAddress
	rollupFee, err := evmoutbound.RollupFeeCeiling(ctx, func(ctx context.Context, input []byte) ([]byte, error) {
		return caller.CallAtCanonicalHash(ctx, ethereum.CallMsg{From: from, To: &oracle, Data: input}, block)
	}, policy)
	if err != nil {
		return nil, err
	}
	for _, gasMaximum := range gasMaximums {
		if new(big.Int).Add(gasMaximum, rollupFee).Cmp(policy.MaximumTotalFeeAtomic) > 0 {
			return nil, fmt.Errorf("EVM total fee with its L1 data fee %w", evmoutbound.ErrFeeOverCeiling)
		}
	}
	return rollupFee, nil
}

type canonicalAccountCodeRPC interface {
	CodeAtCanonicalHash(context.Context, common.Address, common.Hash) ([]byte, error)
}

func RequireCodeFreeAccounts(
	ctx context.Context,
	node canonicalAccountCodeRPC,
	blockHash common.Hash,
	accounts ...common.Address,
) error {
	for _, account := range accounts {
		code, err := node.CodeAtCanonicalHash(ctx, account, blockHash)
		if err != nil {
			return err
		}
		if code == nil || len(code) != 0 {
			return ErrUnsupportedSweepAccount
		}
	}
	return nil
}

// Ethereum USDT's transfer returns nothing and refuses only by reverting; a codeless account also answers nothing.
func RequireERC20TransferReturn(
	ctx context.Context,
	node canonicalAccountCodeRPC,
	blockHash common.Hash,
	token common.Address,
	output []byte,
) error {
	want := make([]byte, 32)
	want[31] = 1
	if bytes.Equal(output, want) {
		return nil
	}
	if len(output) != 0 {
		return ErrUnsupportedERC20TransferReturn
	}
	code, err := node.CodeAtCanonicalHash(ctx, token, blockHash)
	if err != nil {
		return tokenRPC(err)
	}
	if len(code) == 0 {
		return ErrUnsupportedERC20TransferReturn
	}
	return nil
}

func ERC20TransferData(destination common.Address, amount *big.Int) ([]byte, error) {
	if destination == (common.Address{}) || amount == nil || amount.Sign() <= 0 ||
		amount.BitLen() > 256 {
		return nil, errors.New("invalid EVM ERC-20 transfer calldata")
	}
	data := make([]byte, 4+32+32)
	copy(data[:4], crypto.Keccak256([]byte("transfer(address,uint256)"))[:4])
	copy(data[4+12:4+32], destination[:])
	amount.FillBytes(data[4+32:])
	return data, nil
}

type EVMBalanceRPC interface {
	ChainID(context.Context) (*big.Int, error)
	BalanceAtCanonicalHash(context.Context, common.Address, common.Hash) (*big.Int, error)
}

type ERC20BalanceRPC interface {
	EVMBalanceRPC
	ERC20BalanceAtCanonicalHash(context.Context, common.Address, common.Address, common.Hash) (*big.Int, error)
}

func identifyBalanceNode(
	ctx context.Context, network uuid.UUID, chainID int64, node EVMBalanceRPC, rpc func(error) error, wrong error,
) error {
	return oncePerPass(ctx, network, func() error {
		observed, err := node.ChainID(ctx)
		if err != nil {
			return rpc(err)
		}
		if observed == nil || !observed.IsInt64() || observed.Int64() != chainID {
			return wrong
		}
		return nil
	})
}

// The source's native at the canonical block the ledger's balance is projected to; the ceiling is the lower of the two.
func ReadEVMNative(
	ctx context.Context, network uuid.UUID, chainID int64, node EVMBalanceRPC, source, blockHash string,
) (*big.Int, error) {
	rpc := func(err error) error { return &NativeObservationRPCError{Cause: err} }
	if err := identifyBalanceNode(ctx, network, chainID, node, rpc, ErrNativeObservationNode); err != nil {
		return nil, err
	}
	balance, err := node.BalanceAtCanonicalHash(ctx, common.HexToAddress(source), common.HexToHash(blockHash))
	if err != nil {
		return nil, rpc(err)
	}
	if !validAtomic(balance) {
		return nil, ErrNativeObservationNode
	}
	return new(big.Int).Set(balance), nil
}

// The source's token and native at the canonical block, read by address: a top-up the ledger has not linked counts.
func ReadERC20(
	ctx context.Context, network uuid.UUID, chainID int64, node ERC20BalanceRPC, source, contract, blockHash string,
) (token, native *big.Int, err error) {
	rpc := func(err error) error { return &ERC20ObservationRPCError{Cause: err} }
	if err := identifyBalanceNode(ctx, network, chainID, node, rpc, ErrERC20ObservationNode); err != nil {
		return nil, nil, err
	}
	holder, block := common.HexToAddress(source), common.HexToHash(blockHash)
	token, err = node.ERC20BalanceAtCanonicalHash(ctx, holder, common.HexToAddress(contract), block)
	if err != nil {
		return nil, nil, rpc(err)
	}
	if !validAtomic(token) {
		return nil, nil, ErrERC20ObservationNode
	}
	native, err = node.BalanceAtCanonicalHash(ctx, holder, block)
	if err != nil {
		return nil, nil, rpc(err)
	}
	if !validAtomic(native) {
		return nil, nil, ErrERC20ObservationNode
	}
	return new(big.Int).Set(token), new(big.Int).Set(native), nil
}
