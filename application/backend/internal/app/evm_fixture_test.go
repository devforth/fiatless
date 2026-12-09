package app

import (
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"gorm.io/gorm"
)

// Chain id -> the height a reorg replaced: that block and every later one carry other contents.
var evmTestForks sync.Map

// A real header: the source hashes it itself; the chain id is the state root, so networks never share hashes.
func evmTestHeader(chainID, number int64) *types.Header {
	parent := common.Hash{}
	if number > 0 {
		parent = evmTestHeader(chainID, number-1).Hash()
	}
	extra := []byte{}
	if fork, forked := evmTestForks.Load(chainID); forked && number >= fork.(int64) {
		extra = []byte("fork")
	}
	return &types.Header{
		ParentHash: parent, UncleHash: types.EmptyUncleHash,
		Root: common.BigToHash(big.NewInt(chainID)), TxHash: types.EmptyTxsHash,
		ReceiptHash: types.EmptyReceiptsHash,
		Difficulty:  big.NewInt(0), Number: big.NewInt(number),
		GasLimit: 30_000_000, GasUsed: 0,
		Time: 1_700_000_000, Extra: extra, BaseFee: big.NewInt(7),
	}
}

// Serves whatever head the test stores last, so a scanner has new blocks to read.
func evmTestNode(t *testing.T, chainID int64, head *atomic.Int64) string {
	t.Helper()
	node := httptest.NewServer(evmTestHandler(t, chainID, head))
	t.Cleanup(node.Close)
	return node.URL
}

func evmTestHandler(t *testing.T, chainID int64, head *atomic.Int64) http.Handler {
	t.Helper()
	block := func(number int64) map[string]any {
		encoded, err := json.Marshal(evmTestHeader(chainID, number))
		if err != nil {
			t.Errorf("marshal header %d: %v", number, err)
		}
		var body map[string]any
		if err := json.Unmarshal(encoded, &body); err != nil {
			t.Errorf("decode header %d: %v", number, err)
		}
		body["transactions"] = []any{}
		body["uncles"] = []any{}
		return body
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string          `json:"method"`
			Params []any           `json:"params"`
			ID     json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		tip := head.Load()
		var result any
		switch request.Method {
		case "eth_chainId":
			result = "0x" + strconv.FormatInt(chainID, 16)
		case "eth_blockNumber":
			result = "0x" + strconv.FormatInt(tip, 16)
		case "eth_getBlockByNumber":
			result = block(evmTestRequestedHeight(request.Params, tip))
		case "eth_getBlockByHash":
			result = block(tip)
		case "eth_getCode":
			result = "0x"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": request.ID, "result": result,
		})
	})
}

func evmTestRequestedHeight(params []any, tip int64) int64 {
	if len(params) == 0 {
		return tip
	}
	tag, ok := params[0].(string)
	if !ok {
		return tip
	}
	height, err := strconv.ParseInt(strings.TrimPrefix(tag, "0x"), 16, 64)
	if err != nil {
		return tip
	}
	return height
}

// Staged dynamic networks, each with its own node profile, sharing one signer.
type dynamicEVMFixture struct {
	admin *gorm.DB
	heads map[int64]*atomic.Int64
}

func newDynamicEVMFixture(t *testing.T, admin *gorm.DB, chainIDs ...int64) *dynamicEVMFixture {
	t.Helper()
	fixture := &dynamicEVMFixture{admin: admin, heads: map[int64]*atomic.Int64{}}
	var nodes []string
	for _, chainID := range chainIDs {
		stageDynamicEVMNetworkWith(t, admin, runtimeconfig.DynamicEVMMetaV1{
			SchemaVersion: runtimeconfig.DynamicEVMSchemaVersion, Environment: "testnet",
			ChainID: chainID, SignerProfile: "app-signer",
			NodeProfile: fmt.Sprintf("app-node-%d", chainID), Slip44: 60, NativeDecimals: 18,
		})
		head := &atomic.Int64{}
		head.Store(100)
		fixture.heads[chainID] = head
		// Keyed like a provider URL: no recorded failure may repeat it.
		t.Setenv(fmt.Sprintf("APP_%d_RPC_URL", chainID),
			evmTestNode(t, chainID, head)+"/rpc-path-secret?key=query-secret")
		nodes = append(nodes, fmt.Sprintf(
			`{"id":"app-node-%d","environment":"testnet","chain_id":%d,"provider":"approved-rpc",`+
				`"rpc_url_env":"APP_%d_RPC_URL","rps":50}`, chainID, chainID, chainID))
	}
	t.Setenv("APP_DYNAMIC_MNEMONIC", compositionMnemonic)
	t.Setenv("EVM_DYNAMIC_ALLOW_PRIVATE_ENDPOINTS", "true")
	t.Setenv("EVM_DYNAMIC_SIGNER_PROFILES_JSON",
		`[{"id":"app-signer","environment":"testnet","mnemonic_env":"APP_DYNAMIC_MNEMONIC"}]`)
	t.Setenv("EVM_DYNAMIC_NODE_PROFILES_JSON", "["+strings.Join(nodes, ",")+"]")
	return fixture
}

var compositionMnemonic = testutil.PrivateMnemonic
