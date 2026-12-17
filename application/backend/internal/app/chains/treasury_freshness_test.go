package chains

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
)

// Answers eth_getTransactionCount and eth_getCode at one block, recording what it was asked.
type fakeAccountState struct {
	nonce uint64
	code  []byte
	fail  error
	asked []string
}

func (f *fakeAccountState) CallContext(_ context.Context, result any, method string, args ...any) error {
	f.asked = append(f.asked, fmt.Sprint(method, args))
	if f.fail != nil {
		return f.fail
	}
	switch method {
	case "eth_getTransactionCount":
		*result.(*hexutil.Uint64) = hexutil.Uint64(f.nonce)
	case "eth_getCode":
		*result.(*hexutil.Bytes) = f.code
	default:
		return fmt.Errorf("unexpected %s", method)
	}
	return nil
}

const usedEVMTreasury = "0xdb3D8F08b815FA39900935C33A337Ac6BfbbcAbA"

// An EVM treasury is used once it sent a transaction or held code, as of the floor it is judged at.
func TestAnEVMTreasuryIsUsedOnceItSentOrHeldCodeAtItsFloor(t *testing.T) {
	codeOf := func(err error) string {
		if named, ok := errors.AsType[*historybackfill.SafeError](err); ok {
			return named.Code
		}
		return fmt.Sprint(err)
	}
	for name, tc := range map[string]struct {
		node fakeAccountState
		want string
	}{
		"fresh":            {fakeAccountState{}, "<nil>"},
		"sent once":        {fakeAccountState{nonce: 1}, historybackfill.UsedBeforeCode},
		"held code":        {fakeAccountState{code: []byte{0xef, 0x01, 0x00}}, historybackfill.UsedBeforeCode},
		"node unreachable": {fakeAccountState{fail: errors.New("connection refused")}, "history_evm_node_unavailable"},
	} {
		node := tc.node
		got := codeOf(EVMFreshness{Node: &node}.Fresh(context.Background(), usedEVMTreasury, 42))
		if got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
		if len(node.asked) == 0 || node.asked[0] != "eth_getTransactionCount["+usedEVMTreasury+" 0x2a]" {
			t.Errorf("%s asked %v, want the nonce at block 42 first", name, node.asked)
		}
	}
}
