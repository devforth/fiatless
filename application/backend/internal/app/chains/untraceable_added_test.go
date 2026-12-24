package chains

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/chainids"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/wallet"
)

const untraceableAddedPosition = 101

// A network added by its settings, node and archive in one: composition's chain, whose block 101 holds a call that
// pays the main wallet 42 wei and a transaction no node traces, so the block's trace and that one's answer time out.
// Each block after it up to last holds one more such transaction.
type untraceableAddedChain struct {
	chainID             int64
	tip                 atomic.Int64
	paying, untraceable common.Hash
	sender, contract    common.Address
	payee               common.Address
	blockTraces         atomic.Int64
	last                int64
	url                 string
}

// Composition's header, with a transactions root other than the empty one where the block holds transactions.
func (c *untraceableAddedChain) header(height int64) *types.Header {
	header := evmCompositionHeaderFor(c.chainID, height)
	if height > untraceableAddedPosition {
		header.ParentHash = c.header(height - 1).Hash()
	}
	if listed := c.transactionsAt(height); len(listed) > 0 {
		header.TxHash = crypto.Keccak256Hash(listed[0].Bytes())
	}
	return header
}

func (c *untraceableAddedChain) transactionsAt(height int64) []common.Hash {
	switch {
	case height == untraceableAddedPosition:
		return []common.Hash{c.paying, c.untraceable}
	case height > untraceableAddedPosition && height <= c.last:
		return []common.Hash{crypto.Keccak256Hash([]byte("untraceable at " + strconv.FormatInt(height, 10)))}
	}
	return nil
}

func newUntraceableAddedChain(t *testing.T, chainID int64, payee common.Address) *untraceableAddedChain {
	t.Helper()
	c := &untraceableAddedChain{
		chainID: chainID, payee: payee, last: untraceableAddedPosition,
		paying:      crypto.Keccak256Hash([]byte("paying")),
		untraceable: crypto.Keccak256Hash([]byte("untraceable")),
		sender:      common.HexToAddress("0x5000000000000000000000000000000000000005"),
		contract:    common.HexToAddress("0x6000000000000000000000000000000000000006"),
	}
	c.tip.Store(100)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&call)
		result, failure := c.answer(t, call.Method, call.Params)
		answer := map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": result}
		if failure != nil {
			answer = map[string]any{"jsonrpc": "2.0", "id": call.ID, "error": failure}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(server.Close)
	c.url = server.URL
	return c
}

func (c *untraceableAddedChain) answer(t *testing.T, method string, params []json.RawMessage) (any, any) {
	timeout := map[string]any{"code": -32000, "message": "execution timeout"}
	var subject string
	if len(params) > 0 {
		_ = json.Unmarshal(params[0], &subject)
	}
	switch method {
	case "eth_chainId":
		return hexutil.EncodeUint64(uint64(c.chainID)), nil
	case "eth_blockNumber":
		return hexutil.EncodeUint64(uint64(c.tip.Load())), nil
	case "eth_getCode":
		return "0x", nil
	case "eth_getBlockByNumber":
		height := c.tip.Load()
		if number, err := hexutil.DecodeUint64(subject); err == nil {
			height = int64(number)
		}
		if height > c.tip.Load() {
			return nil, nil
		}
		return c.block(t, height), nil
	case "eth_getBlockReceipts":
		for height := int64(untraceableAddedPosition); height <= c.last; height++ {
			header := c.header(height)
			if subject != header.Hash().Hex() {
				continue
			}
			var receipts []*types.Receipt
			for index, hash := range c.transactionsAt(height) {
				receipts = append(receipts, &types.Receipt{
					Type: types.LegacyTxType, Status: types.ReceiptStatusSuccessful, CumulativeGasUsed: 100_000,
					GasUsed: 50_000, EffectiveGasPrice: big.NewInt(3), TxHash: hash, BlockHash: header.Hash(),
					BlockNumber: big.NewInt(height), TransactionIndex: uint(index), Logs: []*types.Log{},
				})
			}
			return receipts, nil
		}
		return []any{}, nil
	case "debug_traceBlockByNumber":
		if number, _ := hexutil.DecodeUint64(subject); len(c.transactionsAt(int64(number))) == 0 {
			return []any{}, nil
		}
		c.blockTraces.Add(1)
		return nil, timeout
	case "debug_traceTransaction":
		var config struct{ Tracer string }
		if len(params) > 1 {
			_ = json.Unmarshal(params[1], &config)
		}
		switch {
		case config.Tracer == "prestateTracer" && subject != c.paying.Hex():
			// The sender pays its own fee; no tracked address moves.
			return map[string]any{"pre": map[string]any{c.sender.Hex(): map[string]any{"balance": "0xf4240"}},
				"post": map[string]any{c.sender.Hex(): map[string]any{"balance": "0xcf850"}}}, nil
		case config.Tracer == "callTracer" && subject == c.paying.Hex():
			return map[string]any{"type": "CALL", "from": c.sender, "to": c.contract, "value": "0x0",
				"calls": []any{map[string]any{"type": "CALL", "from": c.contract, "to": c.payee, "value": "0x2a"}}}, nil
		}
		return nil, timeout
	}
	return nil, nil
}

func (c *untraceableAddedChain) block(t *testing.T, height int64) map[string]any {
	header := c.header(height)
	encoded, err := json.Marshal(header)
	if err != nil {
		t.Errorf("marshal header %d: %v", height, err)
	}
	var block map[string]any
	if err := json.Unmarshal(encoded, &block); err != nil {
		t.Errorf("decode header %d: %v", height, err)
	}
	transactions := []any{}
	for index, hash := range c.transactionsAt(height) {
		transactions = append(transactions, map[string]any{
			"hash": hash, "from": c.sender, "to": c.contract, "value": "0x0", "input": "0x", "type": "0x0",
			"gas": "0xf42400", "gasPrice": "0x3", "nonce": hexutil.EncodeUint64(uint64(index)),
			"v": hexutil.EncodeUint64(uint64(c.chainID)*2 + 35), "r": "0x1", "s": "0x1",
			"blockHash": header.Hash(), "blockNumber": hexutil.EncodeUint64(uint64(height)),
			"transactionIndex": hexutil.EncodeUint64(uint64(index)),
		})
	}
	block["transactions"], block["uncles"] = transactions, []any{}
	return block
}

// The configured seed's m/44'/60'/0'/0/0 address: an added network's main wallet, which the scanner tracks.
var evmTestTreasury = func() common.Address {
	key, err := wallet.NewBIP44KeyGenerator(evmTestMnemonic, "").CreatePrivateKey(60, 0, 0, 0)
	if err != nil {
		panic(err)
	}
	return crypto.PubkeyToAddress(key.PublicKey)
}()

// The network added by its settings, composed and provisioned as a testnet process does; returns its live task.
func composeAddedNetwork(t *testing.T, db *gorm.DB, nodeURL string) (uuid.UUID, tasks.Task) {
	t.Helper()
	blockchainID := addEVMNetwork(t, addedChainID, nodeURL, nil)
	composed, err := provisionEVMChain(t, db, "", nil)
	if err != nil {
		t.Fatalf("provision the added network: %v", err)
	}
	t.Cleanup(func() { _ = composed.Close() })
	live, ok := taskNamed(composed.Tasks(), "canonical-evm-live-"+blockchainID.String())
	if !ok {
		t.Fatalf("no live task among %v", taskNames(composed))
	}
	return blockchainID, live
}

// On an added network, a block no node traces waits out a pause unasked, then resumes from the pass
// evm-untraceable-pass leaves through the network's configured node.
func TestAnAddedNetworkWaitingOnAnUntraceableBlockResumesFromItsDoorsPass(t *testing.T) {
	ctx := context.Background()
	db := testutil.NewPostgresDB(t)
	chain := newUntraceableAddedChain(t, addedChainID, evmTestTreasury)
	blockchainID, live := composeAddedNetwork(t, db, chain.url)
	if err := live.Do(ctx); err != nil {
		t.Fatalf("the scanner at the head: %v", err)
	}

	chain.tip.Store(untraceableAddedPosition)
	var err error
	for try, again := range []string{"at the next cycle", "from "} {
		err = live.Do(ctx)
		if checkpoint := readLiveCheckpoint(t, db, blockchainID); err == nil || errors.Is(err, tasks.ErrBackingOff) ||
			!strings.Contains(err.Error(), "execution timeout") || !strings.Contains(err.Error(), "asked again "+again) ||
			checkpoint.NextPosition != untraceableAddedPosition || checkpoint.LastError == nil ||
			*checkpoint.LastError != chainevm.NodeTraceFailed {
			t.Fatalf("try %d of the untraceable block: checkpoint %+v, step error %v; want a wait at %d named %s",
				try+1, checkpoint, err, untraceableAddedPosition, chainevm.NodeTraceFailed)
		}
	}
	traces := chain.blockTraces.Load()
	if err := live.Do(ctx); !errors.Is(err, tasks.ErrBackingOff) || chain.blockTraces.Load() != traces {
		t.Fatalf("the run after two failed tries: %v, %d block traces (were %d); want the trace's pause waited out",
			err, chain.blockTraces.Load(), traces)
	}

	var out strings.Builder
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		// As the binary opens them: the process's settings and its database role.
		nodes := ops.Dependencies{ReanchorNodes: ReanchorNodes(config.ModeTestnet)}
		err = ops.Run(ctx, runtime, nodes, &out, []string{"evm-untraceable-pass", "-network", blockchainID.String(),
			"-tx", chain.untraceable.Hex(), "-archive", strings.Replace(chain.url, "127.0.0.1", "localhost", 1),
			"-operator", "oncall@example.com", "-reason", "a call loop no node traces"})
	})
	if err != nil {
		t.Fatalf("evm-untraceable-pass on the added network: %v\n%s", err, out.String())
	}

	if err := live.Do(ctx); err != nil {
		t.Fatalf("the passed block: %v", err)
	}
	if checkpoint := readLiveCheckpoint(t, db, blockchainID); checkpoint.NextPosition != untraceableAddedPosition+1 ||
		checkpoint.LastError != nil || checkpoint.Stale || chain.blockTraces.Load() != traces {
		t.Fatalf("after the pass: checkpoint %+v, %d block traces (were %d); want the block committed untraced",
			checkpoint, chain.blockTraces.Load(), traces)
	}
	var credited int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_effects AS effect
		  JOIN chain_events AS event ON event.id = effect.event_id
		 WHERE event.blockchain_id = ? AND event.event_key = ? AND lower(effect.address) = ?
		   AND effect.raw_amount = '42'`,
		blockchainID, "evm:"+chain.paying.Hex()+":native:trace:0", strings.ToLower(evmTestTreasury.Hex())).
		Scan(&credited).Error; err != nil {
		t.Fatal(err)
	}
	if credited != 1 {
		t.Fatalf("%d credits of the traced call's 42 wei to the main wallet, want 1", credited)
	}
}

// On an added network: three blocks in a row no node traces, one door run with -blocks
// 3, and the live task reads all three from their passes without asking their traces again.
func TestAnAddedNetworksRunOfUntraceableBlocksResumesFromOneDoorRun(t *testing.T) {
	ctx := context.Background()
	db := testutil.NewPostgresDB(t)
	chain := newUntraceableAddedChain(t, addedChainID, evmTestTreasury)
	chain.last = untraceableAddedPosition + 2
	blockchainID, live := composeAddedNetwork(t, db, chain.url)
	if err := live.Do(ctx); err != nil {
		t.Fatalf("the scanner at the head: %v", err)
	}
	chain.tip.Store(chain.last + 2)
	if err := live.Do(ctx); err == nil || readLiveCheckpoint(t, db, blockchainID).NextPosition != untraceableAddedPosition {
		t.Fatalf("the first untraceable block: %v; want a wait at %d", err, untraceableAddedPosition)
	}

	untraced := []string{chain.untraceable.Hex()}
	for height := int64(untraceableAddedPosition + 1); height <= chain.last; height++ {
		untraced = append(untraced, chain.transactionsAt(height)[0].Hex())
	}
	var out strings.Builder
	var err error
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		nodes := ops.Dependencies{ReanchorNodes: ReanchorNodes(config.ModeTestnet)}
		err = ops.Run(ctx, runtime, nodes, &out, []string{"evm-untraceable-pass", "-network", blockchainID.String(),
			"-blocks", "3", "-tx", strings.Join(untraced, ","),
			"-archive", strings.Replace(chain.url, "127.0.0.1", "localhost", 1),
			"-operator", "oncall@example.com", "-reason", "a run of call loops no node traces"})
	})
	if err != nil {
		t.Fatalf("evm-untraceable-pass -blocks 3 on the added network: %v\n%s", err, out.String())
	}

	traces := chain.blockTraces.Load()
	if err := live.Do(ctx); err != nil {
		t.Fatalf("the passed run: %v", err)
	}
	if checkpoint := readLiveCheckpoint(t, db, blockchainID); checkpoint.NextPosition != chain.last+3 ||
		checkpoint.LastError != nil || chain.blockTraces.Load() != traces {
		t.Fatalf("after the run's pass: checkpoint %+v, %d block traces (were %d); want the run and the head "+
			"committed, no trace asked", checkpoint, chain.blockTraces.Load(), traces)
	}
	var credited int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_effects AS effect
		  JOIN chain_events AS event ON event.id = effect.event_id
		 WHERE event.blockchain_id = ? AND event.event_key = ? AND lower(effect.address) = ?
		   AND effect.raw_amount = '42'`,
		blockchainID, "evm:"+chain.paying.Hex()+":native:trace:0", strings.ToLower(evmTestTreasury.Hex())).
		Scan(&credited).Error; err != nil {
		t.Fatal(err)
	}
	if credited != 1 {
		t.Fatalf("%d credits of the traced call's 42 wei to the main wallet, want 1", credited)
	}
}

// The other door through the same opener, on an added network whose node pruned the gap.
func TestAnAddedNetworkWedgedPastItsNodesRetentionResumesFromTheReanchorDoorsAnchor(t *testing.T) {
	ctx := context.Background()
	db := testutil.NewPostgresDB(t)
	chain := testutil.NewFakeEVMChain(t, addedChainID, 20)
	blockchainID, live := composeAddedNetwork(t, db, chain.PrunedURL())
	if err := live.Do(ctx); err != nil || readLiveCheckpoint(t, db, blockchainID).NextPosition != 21 {
		t.Fatalf("the scanner did not reach the head: %v", err)
	}
	chain.AddForeignTransaction(21)
	chain.SetHead(300)
	chain.Retain(50)
	if err := live.Do(ctx); err == nil || readLiveCheckpoint(t, db, blockchainID).LastError == nil ||
		*readLiveCheckpoint(t, db, blockchainID).LastError != chainevm.NodeHistoryUnavailable {
		t.Fatalf("a pruned node's empty receipts: %v; want a wait named %s", err, chainevm.NodeHistoryUnavailable)
	}

	var out strings.Builder
	var err error
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		nodes := ops.Dependencies{ReanchorNodes: ReanchorNodes(config.ModeTestnet)}
		err = ops.Run(ctx, runtime, nodes, &out, []string{"reanchor", "-network", blockchainID.String(),
			"-anchor", strconv.FormatUint(chain.Finalized(), 10),
			"-archive", strings.Replace(chain.ArchiveURL(), "127.0.0.1", "localhost", 1),
			"-operator", "oncall@example.com", "-reason", "receipts pruned past the outage"})
	})
	if err != nil {
		t.Fatalf("reanchor on the added network: %v\n%s", err, out.String())
	}
	if err := live.Do(ctx); err != nil {
		t.Fatalf("after the door: %v", err)
	}
	if resumed := readLiveCheckpoint(t, db, blockchainID); resumed.NextPosition != 301 || resumed.LastError != nil ||
		resumed.Stale {
		t.Fatalf("after the door the scanner = %+v; want it at the head, healthy", resumed)
	}
}

// The door's nodes on an added network: the node its setting names, under the checks the built-in networks' doors make.
func TestReanchorNodesOpenAnAddedNetworksNodeFromItsSetting(t *testing.T) {
	ctx := context.Background()
	chain := newUntraceableAddedChain(t, addedChainID, evmTestTreasury)
	blockchainID := addEVMNetwork(t, addedChainID, chain.url, nil)
	open := ReanchorNodes(config.ModeTestnet)
	archiveURL := strings.Replace(chain.url, "127.0.0.1", "localhost", 1)

	configured, archive, err := open(ctx, blockchainID, archiveURL)
	if err != nil {
		t.Fatalf("open the added network's nodes: %v", err)
	}
	configured.Close()
	archive.Close()

	refused := func(t *testing.T, network uuid.UUID, archiveURL, want string) {
		t.Helper()
		_, _, err := open(ctx, network, archiveURL)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "secret-key") ||
			strings.Contains(err.Error(), chain.url) {
			t.Fatalf("error = %v, want %q and no URL", err, want)
		}
	}
	t.Run("an archive on the configured node's host", func(t *testing.T) {
		refused(t, blockchainID, chain.url+"/v1/secret-key",
			"-archive is on the host of EVM_80002_NODE_URL, the node the scanner reads")
	})
	t.Run("a configured node of another chain", func(t *testing.T) {
		t.Setenv("EVM_80002_NODE_URL", testutil.NewFakeEVMChain(t, 97, 5).PrunedURL())
		refused(t, blockchainID, archiveURL, "verify the node at EVM_80002_NODE_URL: EVM RPC chain ID 97 differs")
	})
	t.Run("an archive of another chain", func(t *testing.T) {
		refused(t, blockchainID, strings.Replace(testutil.NewFakeEVMChain(t, 97, 5).ArchiveURL(), "127.0.0.1", "localhost", 1),
			"verify the -archive endpoint: EVM RPC chain ID 97 differs")
	})
	for name, network := range map[string]uuid.UUID{
		"another family's network":   chainids.GetTronBlockchainID(models.TronTestnetNile),
		"no network":                 uuid.Nil,
		"a network no setting names": chainids.DeriveBlockchainID("evm-80003"),
	} {
		t.Run(name, func(t *testing.T) {
			refused(t, network, archiveURL, "is not an EVM network a testnet process scans")
		})
	}
	t.Run("a misconfigured network", func(t *testing.T) {
		t.Setenv("EVM_80002_RPS", "fast")
		refused(t, blockchainID, archiveURL, "EVM_80002_RPS must be a number above 0")
	})
}
