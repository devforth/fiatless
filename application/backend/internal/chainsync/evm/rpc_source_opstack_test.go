package evm

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"reflect"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

// The fixture's receipt as op-geth answers it: go-ethereum's fields plus the rollup ones.
func opStackReceiptJSON(t *testing.T, receipt *types.Receipt, rollup map[string]any) map[string]any {
	t.Helper()
	encoded, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	var answer map[string]any
	if err := json.Unmarshal(encoded, &answer); err != nil {
		t.Fatal(err)
	}
	for field, value := range rollup {
		answer[field] = value
	}
	return answer
}

func opStackSource(t *testing.T, rpc RPC, chainID *big.Int) *RPCSource {
	t.Helper()
	source, err := NewRPCSource(rpc, RPCSourceConfig{ChainID: chainID, OPStack: true})
	if err != nil {
		t.Fatal(err)
	}
	return source
}

// Regression for the final check's three probes: FeeAtomic is what the sender paid, L1 data fee included.
func TestAnOPStackReceiptsL1FeeIsPartOfTheRecordedFee(t *testing.T) {
	for _, test := range []struct {
		name   string
		rollup map[string]any
		want   string
	}{
		{
			name: "a Bedrock-shaped receipt",
			rollup: map[string]any{
				"l1Fee": "0x4c4b40", "l1GasUsed": "0x640", "l1GasPrice": "0xc35", "l1BaseFeeScalar": "0x8dd",
			},
			// 41000 x 10 + 5000000.
			want: "5410000",
		},
		{
			name: "an Ecotone-shaped receipt",
			rollup: map[string]any{
				"l1Fee": "0x2710", "l1GasPrice": "0x5", "l1GasUsed": "0x7d0", "l1BaseFeeScalar": "0x1",
				"l1BlobBaseFee": "0x1", "l1BlobBaseFeeScalar": "0x1",
			},
			want: "420000",
		},
		{
			// op-geth puts the DA footprint in blobGasUsed with no blobGasPrice: no blob fee is charged.
			name: "a Jovian-shaped receipt",
			rollup: map[string]any{
				"l1Fee": "0x2710", "l1GasPrice": "0x5", "l1GasUsed": "0x7d0", "l1BaseFeeScalar": "0x1",
				"l1BlobBaseFee": "0x1", "l1BlobBaseFeeScalar": "0x1",
				"daFootprintGasScalar": "0x190", "blobGasUsed": "0x2ee0",
			},
			want: "420000",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRPCSourceFixture(t)
			rpc := rawFixtureRPC(t, fixture)
			answer := opStackReceiptJSON(t, fixture.receipt, test.rollup)
			rpc.set(t, "eth_getBlockReceipts "+fixture.block.Hash().Hex(), []any{answer})
			rpc.set(t, "eth_getTransactionReceipt "+fixture.tx.Hash().Hex(), answer)

			for _, source := range []*RPCSource{
				sourceWith(t, rpc, fixture.chainID, nil), opStackSource(t, rpc, fixture.chainID),
			} {
				envelope, err := source.Block(context.Background(), 50)
				if err != nil {
					t.Fatal(err)
				}
				if got := envelope.Observations[0].FeeAtomic; got != test.want {
					t.Fatalf("block walk FeeAtomic = %s, want %s: the L1 data fee is part of what the sender paid", got, test.want)
				}
				evidence, err := source.TransactionByHash(context.Background(), strings.ToLower(fixture.tx.Hash().Hex()))
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(evidence.Observation, envelope.Observations[0]) {
					t.Fatalf("by-hash observation differs from the block walk:\n by hash: %#v\n by block: %#v",
						evidence.Observation, envelope.Observations[0])
				}
			}

			// Without eth_getBlockReceipts the per-transaction path reads the same raw receipt.
			rpc.errs["eth_getBlockReceipts "+fixture.block.Hash().Hex()] = methodMissing("eth_getBlockReceipts")
			envelope, err := opStackSource(t, rpc, fixture.chainID).Block(context.Background(), 50)
			if err != nil {
				t.Fatal(err)
			}
			if got := envelope.Observations[0].FeeAtomic; got != test.want {
				t.Fatalf("per-transaction FeeAtomic = %s, want %s", got, test.want)
			}
		})
	}
}

func TestCompleteFeeAtomicAddsTheL1DataFeeOfAPlainOPStackTransfer(t *testing.T) {
	const receiptJSON = `{
		"type": "0x2", "status": "0x1", "cumulativeGasUsed": "0x5208", "gasUsed": "0x5208",
		"effectiveGasPrice": "0x3b9aca00", "logs": [], "logsBloom": "0x` + zeroBloom + `",
		"transactionHash": "0x1111111111111111111111111111111111111111111111111111111111111111",
		"blockHash": "0x2222222222222222222222222222222222222222222222222222222222222222",
		"blockNumber": "0x10", "transactionIndex": "0x1", "contractAddress": null,
		"l1Fee": "0x2d79883d2000", "l1GasPrice": "0x3b9aca00", "l1GasUsed": "0x640", "l1FeeScalar": "1"
	}`
	var receipt types.Receipt
	var rollup rollupReceiptFields
	if err := json.Unmarshal([]byte(receiptJSON), &receipt); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(receiptJSON), &rollup); err != nil {
		t.Fatal(err)
	}
	source := opStackSource(t, &fakeRPC{}, big.NewInt(8453))
	rollupFee, err := source.rollupFee(&receipt, rollup)
	if err != nil {
		t.Fatal(err)
	}
	recorded, err := completeFeeAtomic(nil, &receipt, rollupFee)
	if err != nil {
		t.Fatal(err)
	}
	// 21000 x 1 gwei + 50000 gwei of L1 data.
	if recorded.String() != "71000000000000" {
		t.Fatalf("recorded fee = %s, want 71000000000000: the L1 data fee is part of what the sender paid", recorded)
	}
}

func TestAnOPStackNetworksReceiptWithoutL1FeeIsRefused(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	rpc := rawFixtureRPC(t, fixture)
	source := opStackSource(t, rpc, fixture.chainID)
	if _, err := source.Block(context.Background(), 50); err == nil ||
		!strings.Contains(err.Error(), "OP-stack receipt reports no l1Fee") {
		t.Fatalf("block walk error = %v, want the missing l1Fee refused", err)
	}
	if _, err := source.TransactionByHash(context.Background(), strings.ToLower(fixture.tx.Hash().Hex())); err == nil ||
		!strings.Contains(err.Error(), "OP-stack receipt reports no l1Fee") {
		t.Fatalf("by-hash error = %v, want the missing l1Fee refused", err)
	}
	// A typed-only node cannot report the field at all, so it is refused the same way.
	if _, err := opStackSource(t, fixture.rpc, fixture.chainID).Block(context.Background(), 50); err == nil ||
		!strings.Contains(err.Error(), "OP-stack receipt reports no l1Fee") {
		t.Fatalf("typed block walk error = %v, want the missing l1Fee refused", err)
	}
	// The same receipt on a network that is not OP-stack charges only its execution.
	envelope, err := sourceWith(t, rpc, fixture.chainID, nil).Block(context.Background(), 50)
	if err != nil || envelope.Observations[0].FeeAtomic != "410000" {
		t.Fatalf("non-OP-stack fee = %v, %v; want 410000", envelope, err)
	}
}

// A null raw receipt reads as ethclient's NotFound, never as a receipt to dereference.
func TestANullRawReceiptIsNotFound(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	rpc := rawFixtureRPC(t, fixture)
	rpc.set(t, "eth_getTransactionReceipt "+fixture.tx.Hash().Hex(), nil)
	_, err := opStackSource(t, rpc, fixture.chainID).TransactionByHash(
		context.Background(), strings.ToLower(fixture.tx.Hash().Hex()))
	if !errors.Is(err, ethereum.NotFound) {
		t.Fatalf("by-hash error = %v, want ethereum.NotFound", err)
	}
}

func TestAnOPStackDepositPaysNoRollupFee(t *testing.T) {
	source := opStackSource(t, &fakeRPC{}, big.NewInt(10))
	fee, err := source.rollupFee(&types.Receipt{Type: opStackDepositTransactionType}, rollupReceiptFields{})
	if err != nil || fee.Sign() != 0 {
		t.Fatalf("deposit rollup fee = %v, %v; want 0 with no l1Fee reported", fee, err)
	}
}

func TestTheOperatorFeeIsItsConstantOnlyWhenTheScalarIsZero(t *testing.T) {
	word := func(value uint64) *hexutil.Uint64 { typed := hexutil.Uint64(value); return &typed }
	l1Fee := (*hexutil.Big)(big.NewInt(1000))
	source := opStackSource(t, &fakeRPC{}, big.NewInt(8453))
	receipt := &types.Receipt{Type: types.DynamicFeeTxType, GasUsed: 21_000}
	for _, test := range []struct {
		name   string
		fields rollupReceiptFields
		want   string
		err    string
	}{
		{name: "before Isthmus", fields: rollupReceiptFields{L1Fee: l1Fee}, want: "1000"},
		{name: "a zero scalar charges the constant",
			fields: rollupReceiptFields{L1Fee: l1Fee, OperatorFeeScalar: word(0), OperatorFeeConstant: word(250)},
			want:   "1250"},
		{name: "a scalar is refused, never guessed",
			fields: rollupReceiptFields{L1Fee: l1Fee, OperatorFeeScalar: word(1), OperatorFeeConstant: word(0)},
			err:    "operator fee scalar, which is not modelled"},
		{name: "half the parameters are refused",
			fields: rollupReceiptFields{L1Fee: l1Fee, OperatorFeeConstant: word(250)},
			err:    "only half of the operator fee parameters"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fee, err := source.rollupFee(receipt, test.fields)
			if test.err != "" {
				if err == nil || !strings.Contains(err.Error(), test.err) {
					t.Fatalf("error = %v, want %q", err, test.err)
				}
				return
			}
			if err != nil || fee.String() != test.want {
				t.Fatalf("rollup fee = %v, %v; want %s", fee, err, test.want)
			}
		})
	}
}

type codeRPC struct {
	*fakeRPC
	code json.RawMessage
	err  error
	args []any
}

func (c *codeRPC) CallContext(_ context.Context, result any, method string, args ...any) error {
	if method != "eth_getCode" {
		return methodMissing(method)
	}
	c.args = args
	if c.err != nil {
		return c.err
	}
	return json.Unmarshal(c.code, result)
}

func TestDetectOPStackAsksTheGasPriceOraclePredeploy(t *testing.T) {
	for _, test := range []struct {
		name    string
		node    RPC
		want    bool
		wantErr string
	}{
		{name: "code at the predeploy", node: &codeRPC{code: json.RawMessage(`"0x6080"`)}, want: true},
		{name: "no code at the predeploy", node: &codeRPC{code: json.RawMessage(`"0x"`)}},
		{name: "a null answer is no answer", node: &codeRPC{code: json.RawMessage(`null`)}, wantErr: "no code at all"},
		{name: "a failing node", node: &codeRPC{err: errors.New("502")}, wantErr: "502"},
		{name: "a typed-only node", node: &fakeRPC{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := DetectOPStack(context.Background(), test.node)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("error = %v, want %q", err, test.wantErr)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("DetectOPStack = %v, %v; want %v", got, err, test.want)
			}
			if node, ok := test.node.(*codeRPC); ok &&
				(len(node.args) != 2 || node.args[0] != GasPriceOracleAddress || node.args[1] != "latest") {
				t.Fatalf("eth_getCode args = %v, want the predeploy at latest", node.args)
			}
		})
	}
}

func TestTheGasPriceOracleCallsAreABIEncoded(t *testing.T) {
	call := L1FeeCall([]byte{0x02, 0xab})
	want := "0x49948e0e" +
		"0000000000000000000000000000000000000000000000000000000000000020" +
		"0000000000000000000000000000000000000000000000000000000000000002" +
		"02ab000000000000000000000000000000000000000000000000000000000000"
	if hexutil.Encode(call) != want {
		t.Fatalf("getL1Fee call = %s, want %s", hexutil.Encode(call), want)
	}
	if got := hexutil.Encode(OperatorFeeCall(21_000)); got !=
		"0x275aedd2"+"0000000000000000000000000000000000000000000000000000000000005208" {
		t.Fatalf("getOperatorFee call = %s", got)
	}
	if fee, err := DecodeFeeWord(common.LeftPadBytes([]byte{0x01, 0x00}, 32)); err != nil || fee.Int64() != 256 {
		t.Fatalf("decoded fee = %v, %v; want 256", fee, err)
	}
	if _, err := DecodeFeeWord([]byte{0x01}); err == nil {
		t.Fatal("a short answer decoded as a fee")
	}
}

const zeroBloom = "00000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000" +
	"00000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000" +
	"00000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000" +
	"00000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000"
