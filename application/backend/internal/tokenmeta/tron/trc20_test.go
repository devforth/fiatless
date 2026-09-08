package tron_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"google.golang.org/grpc"

	"fiatless/internal/models"
	"fiatless/internal/tokenmeta"
	trontokenmeta "fiatless/internal/tokenmeta/tron"
	"fiatless/pkg/blockchains/tron/address"
	api "fiatless/pkg/proto/tron/api"
	core "fiatless/pkg/proto/tron/core"
)

// usdtNile is USDT on Nile, in its canonical base58check spelling.
const usdtNile = "TXLAQ63Xg1NAzckPwKHvzw7CSEmLMEqcdj"

type constantCall struct {
	owner, contract, data []byte
}

// answer is what the fake node says to one selector: a result, a reverted
// call (Result.result=false), or a transport error.
type answer struct {
	result [][]byte
	failed bool
	err    error
}

type fakeCaller struct {
	contract    *core.SmartContract
	contractErr error
	answers     map[string]answer
	calls       []constantCall
	getContract [][]byte
}

func (f *fakeCaller) GetContract(_ context.Context, in *api.BytesMessage, _ ...grpc.CallOption) (*core.SmartContract, error) {
	f.getContract = append(f.getContract, in.GetValue())
	if f.contractErr != nil {
		return nil, f.contractErr
	}
	return f.contract, nil
}

func (f *fakeCaller) TriggerConstantContract(_ context.Context, in *core.TriggerSmartContract, _ ...grpc.CallOption) (*api.TransactionExtention, error) {
	f.calls = append(f.calls, constantCall{in.GetOwnerAddress(), in.GetContractAddress(), in.GetData()})
	a, ok := f.answers[hex.EncodeToString(in.GetData())]
	if !ok || a.failed {
		return &api.TransactionExtention{
			Result: &api.Return{Result: false, Message: []byte("REVERT opcode executed")},
		}, nil
	}
	if a.err != nil {
		return nil, a.err
	}
	return &api.TransactionExtention{Result: &api.Return{Result: true}, ConstantResult: a.result}, nil
}

// word is a 32-byte big-endian ABI word.
func word(value int) []byte {
	out := make([]byte, 32)
	for i := 31; value > 0 && i >= 0; i-- {
		out[i] = byte(value & 0xff)
		value >>= 8
	}
	return out
}

// abiString is a dynamic ABI string return: offset, length, padded bytes.
func abiString(text string) []byte {
	padded := make([]byte, (len(text)+31)/32*32)
	copy(padded, text)
	return append(append(word(32), word(len(text))...), padded...)
}

// bytes32 is the pre-standard fixed-width string some tokens still return.
func bytes32(text string) []byte {
	out := make([]byte, 32)
	copy(out, text)
	return out
}

func contractBytes(t *testing.T, base58 string) []byte {
	t.Helper()
	parsed, err := address.NewTronAddressFromBase58(base58)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.Bytes()
}

func usdtLike(t *testing.T) *fakeCaller {
	t.Helper()
	return &fakeCaller{
		contract: &core.SmartContract{
			ContractAddress: contractBytes(t, usdtNile), Bytecode: []byte{0x60, 0x80}, Name: "TetherToken",
		},
		answers: map[string]answer{
			"313ce567": {result: [][]byte{word(6)}},
			"95d89b41": {result: [][]byte{abiString("USDT")}},
			"06fdde03": {result: [][]byte{abiString("Tether USD")}},
		},
	}
}

func TestDescribeReadsTheTokenItself(t *testing.T) {
	node := usdtLike(t)
	got, err := trontokenmeta.NewTRC20Describer(node).Describe(context.Background(), usdtNile)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	want := tokenmeta.Description{
		Standard: models.AssetStandardTronTRC20, Contract: usdtNile,
		Name: "Tether USD", Symbol: "USDT", Decimals: 6,
	}
	if got != want {
		t.Fatalf("description = %+v, want %+v", got, want)
	}

	// The decoder is only as good as what it sent: the exact selector bytes,
	// to the exact contract, from the zero address.
	contract := contractBytes(t, usdtNile)
	if len(node.getContract) != 1 || !bytes.Equal(node.getContract[0], contract) {
		t.Fatalf("GetContract asked for %x, want %x", node.getContract, contract)
	}
	zero := append([]byte{0x41}, make([]byte, 20)...)
	wantData := [][]byte{{0x31, 0x3c, 0xe5, 0x67}, {0x95, 0xd8, 0x9b, 0x41}, {0x06, 0xfd, 0xde, 0x03}}
	if len(node.calls) != len(wantData) {
		t.Fatalf("%d constant calls, want %d: %x", len(node.calls), len(wantData), node.calls)
	}
	for i, call := range node.calls {
		if !bytes.Equal(call.data, wantData[i]) {
			t.Fatalf("call %d sent selector %x, want %x", i, call.data, wantData[i])
		}
		if !bytes.Equal(call.contract, contract) || len(call.contract) != 21 || call.contract[0] != 0x41 {
			t.Fatalf("call %d targeted %x, want %x", i, call.contract, contract)
		}
		if !bytes.Equal(call.owner, zero) {
			t.Fatalf("call %d from %x, want the zero address %x", i, call.owner, zero)
		}
	}
}

func TestDescribeAcceptsABytes32Symbol(t *testing.T) {
	node := usdtLike(t)
	node.answers["95d89b41"] = answer{result: [][]byte{bytes32("MKR")}}
	got, err := trontokenmeta.NewTRC20Describer(node).Describe(context.Background(), usdtNile)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	if got.Symbol != "MKR" || got.Decimals != 6 {
		t.Fatalf("description = %+v", got)
	}
}

func TestDescribeToleratesAMissingSymbol(t *testing.T) {
	node := usdtLike(t)
	node.answers["95d89b41"] = answer{failed: true}
	got, err := trontokenmeta.NewTRC20Describer(node).Describe(context.Background(), usdtNile)
	if err != nil {
		t.Fatalf("a reverting symbol() must not fail the description: %v", err)
	}
	if got.Symbol != "" || got.Name != "Tether USD" || got.Decimals != 6 {
		t.Fatalf("description = %+v, want symbol \"\" with decimals and name intact", got)
	}
}

func TestDescribeDropsANameThatIsNotOne(t *testing.T) {
	cases := map[string][]byte{
		"invalid utf-8":   abiString("Teth\xff\xfeer"),
		"control chars":   abiString("Tether\x00USD\x07"),
		"over 100 bytes":  abiString(strings.Repeat("x", 101)),
		"offset past end": append(word(4096), word(4)...),
		"length past end": append(append(word(32), word(4096)...), make([]byte, 32)...),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			node := usdtLike(t)
			node.answers["06fdde03"] = answer{result: [][]byte{raw}}
			got, err := trontokenmeta.NewTRC20Describer(node).Describe(context.Background(), usdtNile)
			if err != nil {
				t.Fatalf("describe: %v", err)
			}
			if got.Name != "" || got.Symbol != "USDT" || got.Decimals != 6 {
				t.Fatalf("description = %+v, want name \"\"", got)
			}
		})
	}
}

func TestDescribeRefusesAnAddressWithNoContract(t *testing.T) {
	node := usdtLike(t)
	node.contract = &core.SmartContract{}
	_, err := trontokenmeta.NewTRC20Describer(node).Describe(context.Background(), usdtNile)
	if !errors.Is(err, tokenmeta.ErrNotAToken) {
		t.Fatalf("err = %v, want ErrNotAToken", err)
	}
	if len(node.calls) != 0 {
		t.Fatalf("an address with no contract was still called: %x", node.calls)
	}
}

func TestDescribeRefusesDecimalsThatAreNotAByte(t *testing.T) {
	cases := map[string]answer{
		"300":      {result: [][]byte{word(300)}},
		"short":    {result: [][]byte{word(6)[1:]}},
		"empty":    {result: [][]byte{{}}},
		"none":     {result: nil},
		"reverted": {failed: true},
	}
	for name, a := range cases {
		t.Run(name, func(t *testing.T) {
			node := usdtLike(t)
			node.answers["313ce567"] = a
			_, err := trontokenmeta.NewTRC20Describer(node).Describe(context.Background(), usdtNile)
			if !errors.Is(err, tokenmeta.ErrNotAToken) {
				t.Fatalf("err = %v, want ErrNotAToken", err)
			}
		})
	}
}

func TestDescribeRefusesAMalformedAddress(t *testing.T) {
	for _, contract := range []string{
		"", "not-an-address",
		"TXLAQ63Xg1NAzckPwKHvzw7CSEmLMEqcdX", // checksum broken
		"txlaq63xg1nazckpwkhvzw7csemlmeqcdj", // not the canonical spelling
		"0xdAC17F958D2ee523a2206206994597C13D831ec7",
	} {
		node := usdtLike(t)
		_, err := trontokenmeta.NewTRC20Describer(node).Describe(context.Background(), contract)
		if !errors.Is(err, tokenmeta.ErrInvalidContract) {
			t.Fatalf("%q: err = %v, want ErrInvalidContract", contract, err)
		}
		if len(node.getContract) != 0 || len(node.calls) != 0 {
			t.Fatalf("%q reached the node", contract)
		}
	}
}

func TestDescribePropagatesANodeError(t *testing.T) {
	transport := errors.New("rpc error: code = Unavailable desc = connection refused")

	node := usdtLike(t)
	node.answers["313ce567"] = answer{err: transport}
	_, err := trontokenmeta.NewTRC20Describer(node).Describe(context.Background(), usdtNile)
	if !errors.Is(err, transport) || errors.Is(err, tokenmeta.ErrNotAToken) {
		t.Fatalf("err = %v, want the transport error and not ErrNotAToken", err)
	}

	node = usdtLike(t)
	node.contractErr = transport
	_, err = trontokenmeta.NewTRC20Describer(node).Describe(context.Background(), usdtNile)
	if !errors.Is(err, transport) || errors.Is(err, tokenmeta.ErrNotAToken) {
		t.Fatalf("GetContract err = %v, want the transport error and not ErrNotAToken", err)
	}
}
