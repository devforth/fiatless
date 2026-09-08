package evm_test

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/models"
	"fiatless/internal/tokenmeta"
	evmtokenmeta "fiatless/internal/tokenmeta/evm"
)

// usdt is mainnet USDT; the describer keys it lowercase, as admission does.
const (
	usdtChecksummed = "0xdAC17F958D2ee523a2206206994597C13D831ec7"
	usdt            = "0xdac17f958d2ee523a2206206994597c13d831ec7"
)

// rpcCall is one JSON-RPC request the fake saw, flattened to what matters.
type rpcCall struct {
	method, to, data, block string
}

// answer is what the fake node says to one selector: return data, a revert
// (a coded JSON-RPC error), or a transport error.
type answer struct {
	result   string
	reverted bool
	err      error
}

// revertError is the shape geth gives a reverted eth_call: an rpc.Error
// with code 3.
type revertError struct{}

func (revertError) Error() string  { return "execution reverted" }
func (revertError) ErrorCode() int { return 3 }

type fakeCaller struct {
	code    string
	codeErr error
	answers map[string]answer
	calls   []rpcCall
}

func (f *fakeCaller) CallContext(_ context.Context, result any, method string, args ...any) error {
	switch method {
	case "eth_getCode":
		f.calls = append(f.calls, rpcCall{method: method, to: args[0].(string), block: args[1].(string)})
		if f.codeErr != nil {
			return f.codeErr
		}
		return setHex(result, f.code)
	case "eth_call":
		call := args[0].(map[string]any)
		data := call["data"].(string)
		f.calls = append(f.calls, rpcCall{method: method, to: call["to"].(string), data: data, block: args[1].(string)})
		a, ok := f.answers[strings.TrimPrefix(data, "0x")]
		if !ok || a.reverted {
			return revertError{}
		}
		if a.err != nil {
			return a.err
		}
		return setHex(result, a.result)
	}
	return errors.New("unexpected method " + method)
}

// setHex decodes a hex string into result the way the JSON-RPC client would.
func setHex(result any, value string) error {
	return json.Unmarshal([]byte(strconv.Quote(value)), result)
}

// word is a 32-byte big-endian ABI word, hex.
func word(value int) string {
	return "0x" + strings.Repeat("0", 64-len(strconv.FormatInt(int64(value), 16))) + strconv.FormatInt(int64(value), 16)
}

// abiString is a dynamic ABI string return: offset, length, padded bytes.
func abiString(text string) string {
	padded := make([]byte, (len(text)+31)/32*32)
	copy(padded, text)
	return word(32) + strings.TrimPrefix(word(len(text)), "0x") + hexOf(padded)
}

// bytes32 is the pre-standard fixed-width string some tokens still return.
func bytes32(text string) string {
	out := make([]byte, 32)
	copy(out, text)
	return "0x" + hexOf(out)
}

func hexOf(raw []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(raw)*2)
	for _, b := range raw {
		out = append(out, digits[b>>4], digits[b&0x0f])
	}
	return string(out)
}

func usdtLike() *fakeCaller {
	return &fakeCaller{
		code: "0x6080604052",
		answers: map[string]answer{
			"313ce567": {result: word(6)},
			"95d89b41": {result: abiString("USDT")},
			"06fdde03": {result: abiString("Tether USD")},
		},
	}
}

func TestDescribeReadsTheTokenItself(t *testing.T) {
	node := usdtLike()
	got, err := evmtokenmeta.NewERC20Describer(node).Describe(context.Background(), usdtChecksummed)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	want := tokenmeta.Description{
		Standard: models.AssetStandardEVMERC20, Contract: usdt,
		Name: "Tether USD", Symbol: "USDT", Decimals: 6,
	}
	if got != want {
		t.Fatalf("description = %+v, want %+v", got, want)
	}

	// The decoder is only as good as what it sent: eth_getCode first, then
	// the exact selectors to the exact contract, all at latest.
	wantCalls := []rpcCall{
		{method: "eth_getCode", to: usdt, block: "latest"},
		{method: "eth_call", to: usdt, data: "0x313ce567", block: "latest"},
		{method: "eth_call", to: usdt, data: "0x95d89b41", block: "latest"},
		{method: "eth_call", to: usdt, data: "0x06fdde03", block: "latest"},
	}
	if len(node.calls) != len(wantCalls) {
		t.Fatalf("%d node calls, want %d: %+v", len(node.calls), len(wantCalls), node.calls)
	}
	for i, call := range node.calls {
		if call != wantCalls[i] {
			t.Fatalf("call %d = %+v, want %+v", i, call, wantCalls[i])
		}
	}
}

func TestDescribeAcceptsABytes32Symbol(t *testing.T) {
	node := usdtLike()
	node.answers["95d89b41"] = answer{result: bytes32("MKR")}
	got, err := evmtokenmeta.NewERC20Describer(node).Describe(context.Background(), usdt)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	if got.Symbol != "MKR" || got.Decimals != 6 {
		t.Fatalf("description = %+v", got)
	}
}

func TestDescribeToleratesAMissingSymbol(t *testing.T) {
	for name, a := range map[string]answer{
		"reverted": {reverted: true},
		"empty":    {result: "0x"},
	} {
		t.Run(name, func(t *testing.T) {
			node := usdtLike()
			node.answers["95d89b41"] = a
			got, err := evmtokenmeta.NewERC20Describer(node).Describe(context.Background(), usdt)
			if err != nil {
				t.Fatalf("a symbol() that answers nothing must not fail the description: %v", err)
			}
			if got.Symbol != "" || got.Name != "Tether USD" || got.Decimals != 6 {
				t.Fatalf("description = %+v, want symbol \"\" with decimals and name intact", got)
			}
		})
	}
}

func TestDescribeDropsANameThatIsNotOne(t *testing.T) {
	node := usdtLike()
	node.answers["06fdde03"] = answer{result: abiString("Teth\xff\xfeer")}
	got, err := evmtokenmeta.NewERC20Describer(node).Describe(context.Background(), usdt)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	if got.Name != "" || got.Symbol != "USDT" || got.Decimals != 6 {
		t.Fatalf("description = %+v, want name \"\"", got)
	}
}

func TestDescribeRefusesAnAddressWithNoCode(t *testing.T) {
	node := usdtLike()
	node.code = "0x"
	_, err := evmtokenmeta.NewERC20Describer(node).Describe(context.Background(), usdt)
	if !errors.Is(err, tokenmeta.ErrNotAToken) {
		t.Fatalf("err = %v, want ErrNotAToken", err)
	}
	if len(node.calls) != 1 || node.calls[0].method != "eth_getCode" {
		t.Fatalf("an address with no code was still called: %+v", node.calls)
	}
}

func TestDescribeRefusesDecimalsThatAreNotAByte(t *testing.T) {
	cases := map[string]answer{
		"300":      {result: word(300)},
		"short":    {result: "0x06"},
		"empty":    {result: "0x"},
		"reverted": {reverted: true},
	}
	for name, a := range cases {
		t.Run(name, func(t *testing.T) {
			node := usdtLike()
			node.answers["313ce567"] = a
			_, err := evmtokenmeta.NewERC20Describer(node).Describe(context.Background(), usdt)
			if !errors.Is(err, tokenmeta.ErrNotAToken) {
				t.Fatalf("err = %v, want ErrNotAToken", err)
			}
		})
	}
}

func TestDescribeRefusesAMalformedAddress(t *testing.T) {
	for _, contract := range []string{
		"", "not-an-address",
		"0xdac17f958d2ee523a2206206994597c13d831ec",    // 19 bytes
		"0xdac17f958d2ee523a2206206994597c13d831ec7ab", // 21 bytes
		"TXLAQ63Xg1NAzckPwKHvzw7CSEmLMEqcdj",
	} {
		node := usdtLike()
		_, err := evmtokenmeta.NewERC20Describer(node).Describe(context.Background(), contract)
		if !errors.Is(err, tokenmeta.ErrInvalidContract) {
			t.Fatalf("%q: err = %v, want ErrInvalidContract", contract, err)
		}
		if len(node.calls) != 0 {
			t.Fatalf("%q reached the node", contract)
		}
	}
}

func TestDescribePropagatesANodeError(t *testing.T) {
	transport := errors.New("Post \"https://rpc\": connection refused")

	node := usdtLike()
	node.answers["313ce567"] = answer{err: transport}
	_, err := evmtokenmeta.NewERC20Describer(node).Describe(context.Background(), usdt)
	if !errors.Is(err, transport) || errors.Is(err, tokenmeta.ErrNotAToken) {
		t.Fatalf("err = %v, want the transport error and not ErrNotAToken", err)
	}

	node = usdtLike()
	node.codeErr = transport
	_, err = evmtokenmeta.NewERC20Describer(node).Describe(context.Background(), usdt)
	if !errors.Is(err, transport) || errors.Is(err, tokenmeta.ErrNotAToken) {
		t.Fatalf("eth_getCode err = %v, want the transport error and not ErrNotAToken", err)
	}
}
