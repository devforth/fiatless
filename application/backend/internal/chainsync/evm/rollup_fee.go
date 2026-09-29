package evm

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// Every OP-stack chain has this predeploy from genesis; a chain where it has code charges an L1 data fee.
var GasPriceOracleAddress = common.HexToAddress("0x420000000000000000000000000000000000000F")

// OP-stack deposits are bought on L1 and pay no L2, L1 data or operator fee.
const opStackDepositTransactionType = 0x7e

var (
	getL1FeeSelector       = crypto.Keccak256([]byte("getL1Fee(bytes)"))[:4]
	getOperatorFeeSelector = crypto.Keccak256([]byte("getOperatorFee(uint256)"))[:4]
)

// The fields op-geth adds to a receipt; go-ethereum's types.Receipt drops them.
type rollupReceiptFields struct {
	L1Fee               *hexutil.Big    `json:"l1Fee"`
	OperatorFeeScalar   *hexutil.Uint64 `json:"operatorFeeScalar"`
	OperatorFeeConstant *hexutil.Uint64 `json:"operatorFeeConstant"`
}

// A node without raw JSON-RPC cannot report receipt fields, so it is never asked.
func DetectOPStack(ctx context.Context, node RPC) (bool, error) {
	raw, ok := node.(RawRPC)
	if !ok {
		return false, nil
	}
	var code *hexutil.Bytes
	if err := raw.CallContext(ctx, &code, "eth_getCode", GasPriceOracleAddress, "latest"); err != nil {
		return false, fmt.Errorf("read the GasPriceOracle predeploy: %w", err)
	}
	if code == nil {
		return false, errors.New("read the GasPriceOracle predeploy: the node answered no code at all")
	}
	return len(*code) > 0, nil
}

func (s *RPCSource) OPStack() bool { return s.opStack }

// The L1 data fee and the operator fee an OP-stack sender pays beside gasUsed x price.
func (s *RPCSource) rollupFee(receipt *types.Receipt, fields rollupReceiptFields) (*big.Int, error) {
	fee := new(big.Int)
	if receipt.Type == opStackDepositTransactionType {
		return fee, nil
	}
	if fields.L1Fee == nil {
		if s.opStack || fields.OperatorFeeScalar != nil || fields.OperatorFeeConstant != nil {
			return nil, errors.New("OP-stack receipt reports no l1Fee")
		}
		return fee, nil
	}
	fee.Set(fields.L1Fee.ToInt())
	switch {
	case fields.OperatorFeeScalar == nil && fields.OperatorFeeConstant == nil:
	case fields.OperatorFeeScalar == nil || fields.OperatorFeeConstant == nil:
		return nil, errors.New("receipt reports only half of the operator fee parameters")
	case *fields.OperatorFeeScalar != 0:
		// Its formula and rounding changed between hardforks; refused until modelled.
		return nil, errors.New("receipt charges an operator fee scalar, which is not modelled")
	default:
		fee.Add(fee, new(big.Int).SetUint64(uint64(*fields.OperatorFeeConstant)))
	}
	return fee, nil
}

// GasPriceOracle.getL1Fee(bytes): the L1 data fee of these transaction bytes at the queried block.
func L1FeeCall(transaction []byte) []byte {
	call := append([]byte{}, getL1FeeSelector...)
	call = append(call, common.LeftPadBytes(big.NewInt(32).Bytes(), 32)...)
	call = append(call, common.LeftPadBytes(new(big.Int).SetInt64(int64(len(transaction))).Bytes(), 32)...)
	padded := make([]byte, (len(transaction)+31)/32*32)
	copy(padded, transaction)
	return append(call, padded...)
}

// GasPriceOracle.getOperatorFee(uint256): the operator fee for this much gas at the queried block.
func OperatorFeeCall(gas uint64) []byte {
	return append(append([]byte{}, getOperatorFeeSelector...),
		common.LeftPadBytes(new(big.Int).SetUint64(gas).Bytes(), 32)...)
}

func DecodeFeeWord(answer []byte) (*big.Int, error) {
	if len(answer) != 32 {
		return nil, fmt.Errorf("the GasPriceOracle answered %d bytes, want one 32-byte word", len(answer))
	}
	return new(big.Int).SetBytes(answer), nil
}
