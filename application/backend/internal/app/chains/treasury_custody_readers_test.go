package chains

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	evmruntime "fiatless/internal/chainsync/evm/runtime"
	tronruntime "fiatless/internal/chainsync/tron/runtime"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/tasks"
	"fiatless/internal/testutil"
	"fiatless/internal/treasuryreaders"
	"fiatless/internal/xrploutbound"
	tronaddress "fiatless/pkg/blockchains/tron/address"
	"fiatless/pkg/proto/tron/api"
	"fiatless/pkg/proto/tron/core"
	"fiatless/pkg/registry"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"gorm.io/gorm"
)

// A composed chain schedules its reader, and its exact-match check fails without it.
func requireCustodyReader(t *testing.T, chain interface {
	TaskProvider
	TaskSetValidator
}, name string) tasks.Task {
	t.Helper()
	scheduled := chain.Tasks()
	reader, ok := taskNamed(scheduled, name)
	if !ok {
		t.Fatalf("no %s among %v", name, taskNames(chain))
	}
	if !reader.Optional || reader.CycleDelay == nil || reader.Timeout <= 0 || reader.Do == nil {
		t.Fatalf("%s is not a recurring optional task: %+v", name, reader)
	}
	if err := chain.ValidateTasks(scheduled); err != nil {
		t.Fatalf("the composed schedule failed its own coverage check: %v", err)
	}
	without := make([]tasks.Task, 0, len(scheduled))
	for _, task := range scheduled {
		if task.Name != name {
			without = append(without, task)
		}
	}
	if err := chain.ValidateTasks(without); err == nil || !strings.Contains(err.Error(), "task coverage") {
		t.Fatalf("a schedule without %s = %v, want the coverage count refused", name, err)
	}
	return reader
}

// As every lane: nothing is scheduled until Provision succeeds, so an unprovisioned runtime reads no treasury.
func TestAnUnprovisionedEVMBundleSchedulesNoCustodyReader(t *testing.T) {
	networks := registry.NewRegistry()
	if err := networks.RegisterEVMManager(evmSepoliaChainID, &evmSweepResolverManager{blockchainID: uuid.New()}); err != nil {
		t.Fatal(err)
	}
	chain := &evmChain{bundle: &evmruntime.Bundle{}, registry: networks}
	if scheduled := chain.Tasks(); len(scheduled) != 0 {
		t.Fatalf("an unprovisioned EVM bundle scheduled %v", taskNames(chain))
	}
}

type custodyReading struct {
	Position  int64   `gorm:"column:position"`
	BlockHash *string `gorm:"column:block_hash"`
	Balance   string  `gorm:"column:balance"`
}

func nativeCustody(t *testing.T, db *gorm.DB, networkID uuid.UUID) custodyReading {
	t.Helper()
	var readings []custodyReading
	if err := db.Raw(`
		SELECT custody.position, custody.block_hash, trim_scale(custody.treasury_balance)::text AS balance
		  FROM treasury_custody AS custody
		  JOIN chain_assets AS asset ON asset.id = custody.chain_asset_id AND asset.standard = 'native'
		 WHERE custody.blockchain_id = ? AND custody.source = 'node'`, networkID).Scan(&readings).Error; err != nil {
		t.Fatalf("read the treasury's custody: %v", err)
	}
	if len(readings) != 1 {
		t.Fatalf("network %s has %d native custody readings, want 1", networkID, len(readings))
	}
	return readings[0]
}

func treasuryOf(t *testing.T, db *gorm.DB, networkID uuid.UUID) string {
	t.Helper()
	var treasury string
	if err := db.Raw(`SELECT main_wallet FROM wallet_meta WHERE blockchain_id = ?`, networkID).
		Row().Scan(&treasury); err != nil {
		t.Fatalf("read the treasury of %s: %v", networkID, err)
	}
	return treasury
}

// Answers the methods answer takes and passes every other request to the chain's composition node.
func rpcNodeBefore(t *testing.T, upstream string, answer func(method string, params []json.RawMessage) (any, bool)) string {
	t.Helper()
	target, err := url.Parse(upstream)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var request struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
			ID     json.RawMessage   `json:"id"`
		}
		if json.Unmarshal(body, &request) == nil {
			if result, ok := answer(request.Method, request.Params); ok {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
				return
			}
		}
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(node.Close)
	return node.URL
}

func TestTheComposedEVMReaderRecordsEachNetworksTreasury(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	var mu sync.Mutex
	asked := map[string]string{}
	// The treasury's balance only at the finalized block's hash, and only while it is required canonical.
	balanceAt := func(chainID int64) func(string, []json.RawMessage) (any, bool) {
		return func(method string, params []json.RawMessage) (any, bool) {
			if method != "eth_getBalance" || len(params) != 2 {
				return nil, false
			}
			var account string
			var block struct {
				Hash      string `json:"blockHash"`
				Canonical bool   `json:"requireCanonical"`
			}
			_ = json.Unmarshal(params[0], &account)
			_ = json.Unmarshal(params[1], &block)
			if !block.Canonical || !strings.EqualFold(block.Hash, evmCompositionHeaderFor(chainID, 100).Hash().Hex()) {
				return nil, true
			}
			mu.Lock()
			asked[strings.ToLower(account)] = block.Hash
			mu.Unlock()
			return "0x14d1120d7b160000", true
		}
	}
	chain, err := provisionEVMChain(t, db,
		rpcNodeBefore(t, evmCompositionNode(t), balanceAt(evmSepoliaChainID)), map[string]string{
			"BSC_WALLET_MNEMONIC": dynamicTestMnemonic,
			"BSC_NODE_URL": rpcNodeBefore(t, evmCompositionNodeFor(t, evmBSCTestnetChainID),
				balanceAt(evmBSCTestnetChainID)),
			"BSC_RPS": "50",
		})
	if err != nil {
		t.Fatalf("provision Ethereum and BSC: %v", err)
	}
	for networkID, chainID := range map[uuid.UUID]int64{
		constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia): evmSepoliaChainID,
		constants.GetBSCBlockchainID(models.BSCTestnet):                  evmBSCTestnetChainID,
	} {
		reader := requireCustodyReader(t, chain, treasuryreaders.EVMTaskName(networkID))
		if err := reader.Do(context.Background()); err != nil {
			t.Fatalf("read the treasury of chain %d: %v", chainID, err)
		}
		hash := strings.ToLower(evmCompositionHeaderFor(chainID, 100).Hash().Hex())
		reading := nativeCustody(t, db, networkID)
		if reading.Position != 100 || reading.BlockHash == nil || *reading.BlockHash != hash || reading.Balance != "1.5" {
			t.Fatalf("chain %d custody = %+v, want 1.5 at 100 (%s)", chainID, reading, hash)
		}
		mu.Lock()
		_, ok := asked[strings.ToLower(treasuryOf(t, db, networkID))]
		mu.Unlock()
		if !ok {
			t.Fatalf("chain %d's reader never asked about its treasury", chainID)
		}
	}
}

func TestTheComposedSolanaReaderRecordsTheTreasury(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	var asked atomic.Value
	node := rpcNodeBefore(t, solanaCompositionNode(t), func(method string, params []json.RawMessage) (any, bool) {
		if method != "getBalance" || len(params) != 2 {
			return nil, false
		}
		var account string
		var options struct {
			Commitment string `json:"commitment"`
		}
		_ = json.Unmarshal(params[0], &account)
		_ = json.Unmarshal(params[1], &options)
		if options.Commitment != "finalized" {
			return nil, false
		}
		asked.Store(account)
		return map[string]any{"context": map[string]any{"slot": 4242}, "value": 2_500_000_000}, true
	})
	chain, err := provisionSolanaChain(t, db, node, nil)
	if err != nil {
		t.Fatalf("provision testnet Solana: %v", err)
	}
	networkID := constants.GetSolanaBlockchainID(models.SolanaDevnet)
	reader := requireCustodyReader(t, chain, treasuryreaders.SolanaTaskName(networkID))
	if err := reader.Do(context.Background()); err != nil {
		t.Fatalf("read the Solana treasury: %v", err)
	}
	if reading := nativeCustody(t, db, networkID); reading.Position != 4242 || reading.BlockHash != nil ||
		reading.Balance != "2.5" {
		t.Fatalf("custody = %+v, want 2.5 at slot 4242 with no block hash", reading)
	}
	if got, _ := asked.Load().(string); got != treasuryOf(t, db, networkID) {
		t.Fatalf("the reader asked about %q, want the treasury", got)
	}
}

// The treasury read for its reserve is recorded as its custody, on a deposit-only network too.
func TestTheComposedXRPLObserverRecordsTheTreasury(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	var reads atomic.Int64
	chain := &xrplChain{}
	loadXRPLChain(t, chain, db, xrplReserveTestNode(t, &reads),
		map[string]string{"XRPL_OUTBOUND_ENABLED": "false"}, config.ModeTestnet)
	if err := chain.Provision(context.Background()); err != nil {
		t.Fatalf("provision a deposit-only XRPL network: %v", err)
	}
	observer, ok := taskNamed(chain.Tasks(), xrploutbound.ReserveObserverTaskName)
	if !ok {
		t.Fatalf("no %s", xrploutbound.ReserveObserverTaskName)
	}
	if err := observer.Do(context.Background()); err != nil {
		t.Fatalf("read the XRPL treasury: %v", err)
	}
	networkID := constants.GetXRPLBlockchainID(models.XRPLTestnet)
	if reading := nativeCustody(t, db, networkID); reading.Position != xrplSweepTestHead ||
		reading.BlockHash != nil || reading.Balance != "25" {
		t.Fatalf("custody = %+v, want 25 at ledger %d", reading, xrplSweepTestHead)
	}
}

// A Tron node whose chain grows on demand, every block empty, and whose treasury holds a fixed balance.
type tronCustodyTestNode struct {
	api.UnimplementedWalletServer
	genesis []byte
	start   time.Time
	head    atomic.Int64
	balance int64
	asked   atomic.Value
}

func (n *tronCustodyTestNode) id(number int64) []byte {
	if number == 0 {
		return n.genesis
	}
	id := make([]byte, 32)
	binary.BigEndian.PutUint64(id[:8], uint64(number))
	id[31] = 0x7e
	return id
}

func (n *tronCustodyTestNode) block(number int64) *api.BlockExtention {
	parent := make([]byte, 32)
	if number > 0 {
		parent = n.id(number - 1)
	}
	return &api.BlockExtention{Blockid: n.id(number), BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{
		Number: number, ParentHash: parent, Timestamp: n.start.Add(time.Duration(number) * 3 * time.Second).UnixMilli(),
	}}}
}

func (n *tronCustodyTestNode) GetNowBlock2(context.Context, *api.EmptyMessage) (*api.BlockExtention, error) {
	return n.block(n.head.Load()), nil
}

func (n *tronCustodyTestNode) GetBlockByNum2(_ context.Context, request *api.NumberMessage) (*api.BlockExtention, error) {
	if request.GetNum() > n.head.Load() {
		return &api.BlockExtention{}, nil
	}
	return n.block(request.GetNum()), nil
}

func (n *tronCustodyTestNode) GetTransactionInfoByBlockNum(context.Context, *api.NumberMessage) (*api.TransactionInfoList, error) {
	return &api.TransactionInfoList{}, nil
}

func (n *tronCustodyTestNode) GetAccount(_ context.Context, account *core.Account) (*core.Account, error) {
	n.asked.Store(hex.EncodeToString(account.GetAddress()))
	return &core.Account{Address: account.GetAddress(), Balance: n.balance}, nil
}

func startTronCustodyTestNode(t *testing.T, balance int64) (*tronCustodyTestNode, string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	suffix, err := hex.DecodeString(strings.TrimPrefix(tronruntime.NileReference, "0x"))
	if err != nil {
		t.Fatal(err)
	}
	node := &tronCustodyTestNode{genesis: make([]byte, 32), start: time.Now().Add(-time.Hour), balance: balance}
	copy(node.genesis[28:], suffix)
	node.head.Store(1)
	server := grpc.NewServer()
	api.RegisterWalletServer(server, node)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return node, listener.Addr().String()
}

// Through the real client, source and scanner: a head reading is kept once the scanner holds the blocks past it.
func TestTheComposedTronReaderRecordsTheTreasury(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node, address := startTronCustodyTestNode(t, 2_061_889_039)
	chain, err := provisionTronChain(t, db, address, map[string]string{"TRON_RPS": "1000"})
	if err != nil {
		t.Fatalf("provision testnet Tron: %v", err)
	}
	networkID := constants.GetTronBlockchainID(models.TronTestnetNile)
	reader := requireCustodyReader(t, chain, treasuryreaders.TronTaskName(networkID))
	live, ok := taskNamed(chain.Tasks(), "canonical-tron-live-"+networkID.String())
	if !ok {
		t.Fatal("no live scanner task")
	}
	scanTo := func(head int64) {
		node.head.Store(head)
		if err := live.Do(context.Background()); err != nil {
			t.Fatalf("scan to %d: %v", head, err)
		}
	}
	scanTo(30)
	if err := reader.Do(context.Background()); err != nil {
		t.Fatalf("first read: %v", err)
	}
	scanTo(60)
	if err := reader.Do(context.Background()); err != nil {
		t.Fatalf("second read: %v", err)
	}
	reading := nativeCustody(t, db, networkID)
	want := hex.EncodeToString(node.id(30))
	if reading.Position != 30 || reading.BlockHash == nil || *reading.BlockHash != want ||
		reading.Balance != "2061.889039" {
		t.Fatalf("custody = %+v, want 2061.889039 at 30 (%s)", reading, want)
	}
	treasury, err := tronaddress.NewTronAddressFromBase58(treasuryOf(t, db, networkID))
	if err != nil {
		t.Fatal(err)
	}
	if asked, _ := node.asked.Load().(string); asked != hex.EncodeToString(treasury.Bytes()) {
		t.Fatalf("the reader asked about %q, want the treasury %s", asked, treasury)
	}
}
