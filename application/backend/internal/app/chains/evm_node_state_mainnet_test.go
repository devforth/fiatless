package chains

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	evmprovisioning "fiatless/internal/chainsync/evm/provisioning"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type stateRead struct {
	method, account, blockHash string
	canonical                  bool
}

// Answers the account-state reads with an untouched account; everything else goes to the composition node.
type stateNode struct {
	url   string
	mu    sync.Mutex
	reads []stateRead
}

func newStateNode(t *testing.T, chainID int64, head *atomic.Int64) *stateNode {
	t.Helper()
	upstream := evmCompositionNodeAt(t, chainID, head)
	node := &stateNode{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var request struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
			ID     json.RawMessage   `json:"id"`
		}
		if json.Unmarshal(body, &request) == nil {
			if result, ok := node.answer(request.Method, request.Params); ok {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": request.ID, "result": result,
				})
				return
			}
		}
		response, err := http.Post(upstream, "application/json", bytes.NewReader(body))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer response.Body.Close()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.Copy(w, response.Body)
	}))
	t.Cleanup(server.Close)
	node.url = server.URL
	return node
}

func (n *stateNode) answer(method string, params []json.RawMessage) (any, bool) {
	var result any
	switch method {
	case "eth_getTransactionCount", "eth_getBalance":
		result = "0x0"
	case "eth_getCode":
		result = "0x"
	default:
		return nil, false
	}
	var account string
	var selector struct {
		BlockHash        string `json:"blockHash"`
		RequireCanonical bool   `json:"requireCanonical"`
	}
	if len(params) == 2 {
		_ = json.Unmarshal(params[0], &account)
		_ = json.Unmarshal(params[1], &selector)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.reads = append(n.reads, stateRead{
		method: method, account: strings.ToLower(account),
		blockHash: strings.ToLower(selector.BlockHash), canonical: selector.RequireCanonical,
	})
	return result, true
}

func (n *stateNode) readsOf(account string) []stateRead {
	n.mu.Lock()
	defer n.mu.Unlock()
	var matching []stateRead
	for _, read := range n.reads {
		if read.account == strings.ToLower(account) {
			matching = append(matching, read)
		}
	}
	return matching
}

// Counts every request; the envelope is Etherscan's empty answer so nothing downstream breaks.
func countingIndexer(t *testing.T) (string, func() int) {
	t.Helper()
	var mu sync.Mutex
	calls := 0
	indexer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "0", "message": "No transactions found", "result": []any{},
		})
	}))
	t.Cleanup(indexer.Close)
	return indexer.URL, func() int {
		mu.Lock()
		defer mu.Unlock()
		return calls
	}
}

// The deployment runs as fiatless_runtime; the owner connection is only for the audited mainnet step.
func runtimeRoleDB(t *testing.T, owner *gorm.DB) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(
		postgres.Open(testutil.PostgresRoleDSN(t, owner, testutil.PostgresRuntimeRole)),
		&gorm.Config{Logger: logger.Default.LogMode(logger.Error)},
	)
	if err != nil {
		t.Fatalf("connect as %s: %v", testutil.PostgresRuntimeRole, err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

// Mainnet boots on node_state with no Etherscan key, and an allocated wallet completes from the node alone.
func TestMainnetEVMCertifiesAFreshWalletFromItsOwnNode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	owner := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, owner)
	networkID := constants.GetEthereumBlockchainID(models.EthereumMainnet)
	address, path := deriveBuiltinBindingIdentity(t, networkID, "")
	seedBuiltinEVMSignerBinding(t, owner, networkID, ethereumEnvSignerProfile, address, path)
	if err := evmprovisioning.SeedEVMCanonical(ctx, owner, []evmprovisioning.Network{{
		BlockchainID: networkID, ChainID: evmEthereumMainnetChainID,
		NativeDecimals: 18, RequiredConfirmations: 12,
	}}, "node-state-mainnet"); err != nil {
		t.Fatalf("perform the audited mainnet canonical EVM provisioning step: %v", err)
	}
	db := runtimeRoleDB(t, owner)

	head := &atomic.Int64{}
	head.Store(100)
	node := newStateNode(t, evmEthereumMainnetChainID, head)
	indexerURL, indexerCalls := countingIndexer(t)
	chain := loadEVMChain(t, db, node.url, map[string]string{
		"EVM_CANONICAL_TERMINAL_VERIFIER": "node_state",
		"ETHERSCAN_BASE_URL":              indexerURL,
		"ETHERSCAN_API_KEY":               "",

		"ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED": "64",
	}, config.ModeMainnet)
	if err := chain.Provision(ctx); err != nil {
		t.Fatalf("mainnet EVM on node_state did not compose: %v", err)
	}
	scheduled := chain.Tasks()
	if err := chain.ValidateTasks(scheduled); err != nil {
		t.Fatalf("the composed mainnet schedule failed its own coverage check: %v", err)
	}
	for _, task := range scheduled {
		if err := task.Do(ctx); err != nil {
			t.Fatalf("task %s failed on its first tick: %v", task.Name, err)
		}
	}

	// Through the deployment's own allocation path, so the floor is the one activation records.
	if err := createDepositWallet(publicAPIStore(t, db, true, []Chain{chain}),
		networkID, nativeAssetID(networkID), "node-state-mainnet"); err != nil {
		t.Fatalf("mainnet refused a native deposit wallet: %v", err)
	}
	registry, err := DepositWalletAllocatorRegistry([]Chain{chain})
	if err != nil {
		t.Fatal(err)
	}
	allocations, err := walletallocation.NewSQLStore(db, chain.ActivationHook())
	if err != nil {
		t.Fatal(err)
	}
	allocator, err := walletallocation.NewWorker(allocations, registry,
		walletallocation.Config{Enabled: true, WorkerID: "node-state-mainnet"})
	if err != nil {
		t.Fatal(err)
	}
	if err := allocator.ProcessNext(ctx); err != nil {
		t.Fatalf("allocate the deposit wallet: %v", err)
	}
	var wallet struct {
		Address string `gorm:"column:address"`
		Floor   *int64 `gorm:"column:history_floor_position"`
		Status  string `gorm:"column:status"`
	}
	if err := owner.Raw(`
		SELECT address, history_floor_position, status FROM deposit_wallets WHERE blockchain_id = ?
	`, networkID).Scan(&wallet).Error; err != nil {
		t.Fatal(err)
	}
	if wallet.Status != "active" || wallet.Floor == nil {
		t.Fatalf("allocated wallet = %+v, want active with a recorded floor", wallet)
	}
	var boundary struct {
		Position  int64  `json:"position"`
		BlockHash string `json:"block_hash"`
	}
	var raw string
	if err := owner.Raw(`
		SELECT frozen_upper_boundary::text FROM history_backfill_jobs WHERE blockchain_id = ?
	`, networkID).Scan(&raw).Error; err != nil || json.Unmarshal([]byte(raw), &boundary) != nil {
		t.Fatalf("read the wallet's frozen boundary %q: %v", raw, err)
	}
	if boundary.Position != *wallet.Floor {
		t.Fatalf("first walk at %d with floor %d; a fresh allocation freezes both at one block",
			boundary.Position, *wallet.Floor)
	}

	// The scanner moves past the boundary first, so the proof has a later block to read.
	head.Store(110)
	live, ok := taskNamed(scheduled, "canonical-evm-live-"+networkID.String())
	if !ok {
		t.Fatal("mainnet EVM scheduled no live scanner")
	}
	if err := live.Do(ctx); err != nil {
		t.Fatalf("live scan: %v", err)
	}
	var tip struct {
		Position int64  `gorm:"column:position"`
		Hash     string `gorm:"column:last_block_hash"`
	}
	if err := owner.Raw(`
		SELECT next_position - 1 AS position, last_block_hash FROM chain_sync_checkpoints WHERE blockchain_id = ?
	`, networkID).Scan(&tip).Error; err != nil {
		t.Fatal(err)
	}
	if tip.Position <= boundary.Position {
		t.Fatalf("the scanner is at %d, not past the boundary %d", tip.Position, boundary.Position)
	}

	history, ok := taskNamed(scheduled, "canonical-evm-history-backfill")
	if !ok {
		t.Fatal("mainnet EVM scheduled no history task")
	}
	if err := history.Do(ctx); err != nil {
		t.Fatalf("history task: %v", err)
	}
	var status string
	if err := owner.Raw(`SELECT history_sync_status FROM deposit_wallets WHERE blockchain_id = ?`,
		networkID).Scan(&status).Error; err != nil {
		t.Fatal(err)
	}
	if status != "completed" {
		t.Fatalf("mainnet wallet history = %q, want completed from the node", status)
	}
	if calls := indexerCalls(); calls != 0 {
		t.Fatalf("the indexer was asked %d times; node_state certifies from the node alone", calls)
	}
	asked := map[string]bool{}
	for _, read := range node.readsOf(wallet.Address) {
		if read.blockHash != strings.ToLower(tip.Hash) || !read.canonical {
			t.Fatalf("%s read at %s (canonical=%v), want the scanner's block %d %s with requireCanonical",
				read.method, read.blockHash, read.canonical, tip.Position, tip.Hash)
		}
		asked[read.method] = true
	}
	for _, method := range []string{"eth_getTransactionCount", "eth_getCode", "eth_getBalance"} {
		if !asked[method] {
			t.Fatalf("the node was never asked %s for the wallet; asked %v", method, asked)
		}
	}
}
