package evmoutbound

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

type RollupFeeRPC interface {
	CallContext(ctx context.Context, result any, method string, args ...any) error
}

// One call into the GasPriceOracle predeploy: its return data.
type OracleCall func(ctx context.Context, input []byte) ([]byte, error)

// The oracle at the node's latest block.
func LatestOracle(node RollupFeeRPC) OracleCall {
	return func(ctx context.Context, input []byte) ([]byte, error) {
		var answer hexutil.Bytes
		err := node.CallContext(ctx, &answer, "eth_call", map[string]any{
			"to": chainevm.GasPriceOracleAddress, "input": hexutil.Bytes(input),
		}, "latest")
		return answer, err
	}
}

// The L1 and operator fee of any transfer this policy signs, with headroom: a sizing, not a bound, as L1 moves.
func RollupFeeCeiling(ctx context.Context, oracle OracleCall, policy NetworkPolicy) (*big.Int, error) {
	if ctx == nil || oracle == nil || policy.Validate() != nil {
		return nil, errors.New("invalid EVM rollup fee request")
	}
	widest, err := widestSignedTransfer(policy)
	if err != nil {
		return nil, err
	}
	l1Fee, err := askOracle(ctx, oracle, chainevm.L1FeeCall(widest))
	if err != nil {
		return nil, fmt.Errorf("price the L1 data fee: %w", err)
	}
	operatorFee, err := askOracle(ctx, oracle, chainevm.OperatorFeeCall(policy.MaximumGasLimit))
	if isExecutionReverted(err) {
		// An oracle from before Isthmus has no operator fee to charge.
		operatorFee, err = new(big.Int), nil
	}
	if err != nil {
		return nil, fmt.Errorf("price the operator fee: %w", err)
	}
	ceiling := scaleBigIntCeiling(new(big.Int).Add(l1Fee, operatorFee), policy.BaseFeeHeadroomBPS)
	if ceiling.BitLen() > 256 {
		return nil, errors.New("EVM rollup fee exceeds uint256")
	}
	return ceiling, nil
}

func askOracle(ctx context.Context, oracle OracleCall, input []byte) (*big.Int, error) {
	answer, err := oracle(ctx, input)
	if err != nil {
		return nil, err
	}
	return chainevm.DecodeFeeWord(answer)
}

func isExecutionReverted(err error) bool {
	var rpcErr gethrpc.Error
	return errors.As(err, &rpcErr) && strings.Contains(strings.ToLower(rpcErr.Error()), "execution reverted")
}

// Every field at its widest, in bytes that neither compress nor count as zero calldata; priced, never sent.
func widestSignedTransfer(policy NetworkPolicy) ([]byte, error) {
	to := common.BytesToAddress(incompressible("to", common.AddressLength))
	return types.NewTx(&types.DynamicFeeTx{
		ChainID:   new(big.Int).SetUint64(math.MaxUint64),
		Nonce:     math.MaxUint64,
		GasTipCap: new(big.Int).Set(policy.MaximumFeePerGasAtomic),
		GasFeeCap: new(big.Int).Set(policy.MaximumFeePerGasAtomic),
		Gas:       policy.MaximumGasLimit,
		To:        &to,
		Value:     new(big.Int).SetBytes(incompressible("value", 32)),
		Data:      incompressible("data", 4+32+32),
		V:         big.NewInt(1),
		R:         new(big.Int).SetBytes(incompressible("r", 32)),
		S:         new(big.Int).SetBytes(incompressible("s", 32)),
	}).MarshalBinary()
}

func incompressible(label string, size int) []byte {
	out := make([]byte, 0, size+sha256.Size)
	for block := 0; len(out) < size; block++ {
		sum := sha256.Sum256([]byte(fmt.Sprintf("fiatless:rollup-fee-probe:%s:%d", label, block)))
		out = append(out, sum[:]...)
	}
	out = out[:size]
	for index := range out {
		if out[index] == 0 {
			out[index] = 1
		}
	}
	out[0] |= 0x80
	return out
}
