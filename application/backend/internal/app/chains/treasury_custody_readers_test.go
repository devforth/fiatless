package chains

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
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

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	evmruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtime"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	"github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
	"github.com/devforth/fiatless/application/backend/internal/registry"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasuryreaders"
	"github.com/devforth/fiatless/application/backend/internal/xrploutbound"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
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
	t.Parallel()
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
	if err := db.Raw(`SELECT main_address FROM chain_signer_bindings WHERE blockchain_id = ?`, networkID).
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
	t.Parallel()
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
		chainids.GetEthereumBlockchainID(models.EthereumTestnetSepolia): evmSepoliaChainID,
		chainids.GetBSCBlockchainID(models.BSCTestnet):                  evmBSCTestnetChainID,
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
	t.Parallel()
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
	networkID := chainids.GetSolanaBlockchainID(models.SolanaDevnet)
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
	t.Parallel()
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
	networkID := chainids.GetXRPLBlockchainID(models.XRPLTestnet)
	if reading := nativeCustody(t, db, networkID); reading.Position != xrplSweepTestHead ||
		reading.BlockHash != nil || reading.Balance != "25" {
		t.Fatalf("custody = %+v, want 25 at ledger %d", reading, xrplSweepTestHead)
	}
}

// A Tron node whose chain grows on demand, every block empty, and whose treasury holds a fixed balance.
// As java-tron: the wallet answers from the head state, which counts the pool.
type tronCustodyTestNode struct {
	api.UnimplementedWalletServer
	genesis []byte
	start   time.Time
	head    atomic.Int64
	balance int64
	pooled  int64
	asked   atomic.Value
	// The block the balance history was last asked at.
	balanceAt atomic.Int64
	// As TronGrid mainnet: no balance history, so 0 at every block.
	noHistory bool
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
	return &core.Account{Address: account.GetAddress(), Balance: n.balance + n.pooled}, nil
}

// As java-tron with balance history: only its own block at the height, and the treasury unchanged since genesis. The
// pool is on no block.
func (n *tronCustodyTestNode) GetAccountBalance(
	_ context.Context, request *core.AccountBalanceRequest,
) (*core.AccountBalanceResponse, error) {
	at := request.GetBlockIdentifier()
	n.balanceAt.Store(at.GetNumber())
	if at.GetNumber() > n.head.Load() || !bytes.Equal(at.GetHash(), n.id(at.GetNumber())) {
		return nil, errors.New("number and hash do not match")
	}
	if n.noHistory {
		return &core.AccountBalanceResponse{BlockIdentifier: at}, nil
	}
	return &core.AccountBalanceResponse{
		Balance: n.balance, BlockIdentifier: &core.BlockBalanceTrace_BlockIdentifier{Hash: n.genesis},
	}, nil
}

// The node's solidity service, on its own port: the state at the solidified block, 18 behind the head as on Nile.
type tronSolidityTestNode struct {
	api.UnimplementedWalletSolidityServer
	node *tronCustodyTestNode
}

const tronSolidifiedLag = 18

func (s tronSolidityTestNode) GetNowBlock2(context.Context, *api.EmptyMessage) (*api.BlockExtention, error) {
	return s.node.block(max(s.node.head.Load()-tronSolidifiedLag, 1)), nil
}

// The Nile treasury's stake as the node reported it: 4000 TRX frozen or delegated.
func (s tronSolidityTestNode) GetAccount(_ context.Context, account *core.Account) (*core.Account, error) {
	s.node.asked.Store(hex.EncodeToString(account.GetAddress()))
	return &core.Account{
		Address: account.GetAddress(), Balance: s.node.balance,
		FrozenV2: []*core.Account_FreezeV2{
			{Amount: 2_562_000_000}, {Type: core.ResourceCode_ENERGY, Amount: 1_000_000_000},
			{Type: core.ResourceCode_TRON_POWER},
		},
		DelegatedFrozenV2BalanceForBandwidth: 438_000_000,
	}, nil
}

// The wallet's address, then the solidity service's.
func startTronCustodyTestNode(t *testing.T, balance, pooled int64) (*tronCustodyTestNode, string, string) {
	t.Helper()
	suffix, err := hex.DecodeString(strings.TrimPrefix(tronruntime.NileReference, "0x"))
	if err != nil {
		t.Fatal(err)
	}
	node := &tronCustodyTestNode{
		genesis: make([]byte, 32), start: time.Now().Add(-time.Hour), balance: balance, pooled: pooled,
	}
	copy(node.genesis[28:], suffix)
	node.head.Store(1)
	wallet, solidity := grpc.NewServer(), grpc.NewServer()
	api.RegisterWalletServer(wallet, node)
	api.RegisterWalletSolidityServer(solidity, tronSolidityTestNode{node: node})
	addresses := make([]string, 0, 2)
	for _, server := range []*grpc.Server{wallet, solidity} {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = server.Serve(listener) }()
		t.Cleanup(server.Stop)
		addresses = append(addresses, listener.Addr().String())
	}
	return node, addresses[0], addresses[1]
}

// Scans to 30 and reads, then to 60 and reads again to confirm, through the real client, source and scanner; kept once
// the scanner holds 100 blocks past the later read.
func readComposedTronTreasury(t *testing.T, pooled int64) (*gorm.DB, uuid.UUID, *tronCustodyTestNode) {
	t.Helper()
	db, networkID, node, reads := readComposedTron(t, pooled, true)
	if err := errors.Join(reads...); err != nil {
		t.Fatal(err)
	}
	return db, networkID, node
}

// Each read's outcome, on a node with or without balance history.
func readComposedTron(t *testing.T, pooled int64, history bool) (*gorm.DB, uuid.UUID, *tronCustodyTestNode, []error) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node, address, solidity := startTronCustodyTestNode(t, 2_061_889_039, pooled)
	node.noHistory = !history
	chain, err := provisionTronChain(t, db, address, map[string]string{
		"TRON_RPS": "1000", "TRON_SOLIDITY_NODE_ADDRESS": solidity,
	})
	if err != nil {
		t.Fatalf("provision testnet Tron: %v", err)
	}
	networkID := chainids.GetTronBlockchainID(models.TronTestnetNile)
	reader := requireCustodyReader(t, chain, treasuryreaders.TronTaskName(networkID))
	live, ok := taskNamed(chain.Tasks(), "canonical-tron-live-"+networkID.String())
	if !ok {
		t.Fatal("no live scanner task")
	}
	var reads []error
	for _, head := range []int64{30, 60, 60 + 100} {
		node.head.Store(head)
		// One drain scans at most 60 blocks.
		for range 2 {
			if err := live.Do(context.Background()); err != nil {
				t.Fatalf("scan to %d: %v", head, err)
			}
		}
		reads = append(reads, reader.Do(context.Background()))
	}
	return db, networkID, node, reads
}

// TronGrid mainnet keeps no balance history: TRX is kept on the tokens' window instead, and the first read names it.
func TestTheComposedTronReaderRecordsTRXWhereTheNodeKeepsNoBalanceHistory(t *testing.T) {
	t.Parallel()
	db, networkID, node, reads := readComposedTron(t, 1_000_000, false)
	if len(reads) != 3 || !errors.Is(reads[0], treasuryreaders.ErrTRXCustodyFallback) ||
		!strings.Contains(reads[0].Error(), "is 0 sun, the solidified account's 2061889039 sun") ||
		errors.Join(reads[1:]...) != nil {
		t.Fatalf("the reads = %v, want the fallback named by the first alone, with its cause", reads)
	}
	reading := nativeCustody(t, db, networkID)
	solidified := int64(60 - tronSolidifiedLag)
	want := hex.EncodeToString(node.id(solidified))
	if reading.Balance != "2061.889039" || reading.Position != solidified || reading.BlockHash == nil ||
		*reading.BlockHash != want {
		t.Fatalf("custody = %+v, want the solidified 2061.889039 at block %d (%s)", reading, solidified, want)
	}
}

// The reading is the solidified state at its block, so a transfer still in the node's pool is not in it.
func TestTheComposedTronReaderLeavesAPooledTransferOut(t *testing.T) {
	t.Parallel()
	db, networkID, node := readComposedTronTreasury(t, 1_000_000)
	reading := nativeCustody(t, db, networkID)
	if reading.Balance != "2061.889039" {
		t.Fatalf("custody = %s, want 2061.889039: the pooled 1 TRX is on no block yet", reading.Balance)
	}
	// TRX at a block is kept on the first read, at its solidified block, and the later reads of it hold that position.
	solidified := int64(30 - tronSolidifiedLag)
	want := hex.EncodeToString(node.id(solidified))
	if reading.Position != solidified || reading.BlockHash == nil || *reading.BlockHash != want {
		t.Fatalf("custody = %+v, want the first read's solidified block %d (%s)", reading, solidified, want)
	}
	treasury, err := tronaddress.NewTronAddressFromBase58(treasuryOf(t, db, networkID))
	if err != nil {
		t.Fatal(err)
	}
	if asked, _ := node.asked.Load().(string); asked != hex.EncodeToString(treasury.Bytes()) {
		t.Fatalf("the reader asked about %q, want the treasury %s", asked, treasury)
	}
	if at, latest := node.balanceAt.Load(), int64(60-tronSolidifiedLag); at != latest {
		t.Fatalf("the wallet's balance history was asked at %d, want the latest read's solidified block %d", at, latest)
	}
}

// Staked TRX is recorded apart from the spendable balance.
func TestTheComposedTronReaderRecordsTheStakeApart(t *testing.T) {
	t.Parallel()
	db, networkID, _ := readComposedTronTreasury(t, 0)
	var staked []string
	if err := db.Raw(`
		SELECT COALESCE(trim_scale(custody.staked_balance)::text, 'NULL')
		  FROM treasury_custody AS custody
		  JOIN chain_assets AS asset ON asset.id = custody.chain_asset_id AND asset.standard = 'native'
		 WHERE custody.blockchain_id = ?`, networkID).Scan(&staked).Error; err != nil {
		t.Fatal(err)
	}
	if len(staked) != 1 || staked[0] != "4000" {
		t.Fatalf("staked = %v, want the 4000 TRX frozen or delegated", staked)
	}
	if reading := nativeCustody(t, db, networkID); reading.Balance != "2061.889039" {
		t.Fatalf("custody = %s, want the spendable 2061.889039 alone", reading.Balance)
	}
}

// Keeps the API key each call carried.
type tronSolidityKeySpy struct {
	api.UnimplementedWalletSolidityServer
	mu   sync.Mutex
	seen []metadata.MD
}

func (s *tronSolidityKeySpy) GetNowBlock2(ctx context.Context, _ *api.EmptyMessage) (*api.BlockExtention, error) {
	incoming, _ := metadata.FromIncomingContext(ctx)
	s.mu.Lock()
	s.seen = append(s.seen, incoming)
	s.mu.Unlock()
	id := make([]byte, 32)
	id[31] = 0x5d
	return &api.BlockExtention{Blockid: id, BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{Number: 7}}}, nil
}

// What the last call carried under header.
func (s *tronSolidityKeySpy) last(header string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.seen[len(s.seen)-1].Get(header), ",")
}

// As the wallet's connection: the API key on every call, TLS when switched on, and TRON_RPS as the ceiling.
func TestTheTronSolidityConnectionDialsAsTheWalletDoes(t *testing.T) {
	t.Parallel()
	spy := &tronSolidityKeySpy{}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	api.RegisterWalletSolidityServer(server, spy)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	address := listener.Addr().String()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// The chain's own wallet client, dialed and tested apart; never called here.
	wallet := api.NewWalletClient(nil)
	if _, err := treasuryreaders.DialTronSolidity(address, 0, false, "", "", nil); err == nil {
		t.Fatal("a reader with no wallet to read the balance history from was dialed")
	}

	// TRON_API_KEY_HEADER names where the key goes; gRPC sends header names lowercased.
	for _, tc := range []struct{ header, key, sentAs string }{
		{"", "key-123", "tron-pro-api-key"},
		{"TRON-PRO-API-KEY", "key-456", "tron-pro-api-key"},
		{"x-token", "key-789", "x-token"},
		{"", "", "tron-pro-api-key"},
	} {
		node, err := treasuryreaders.DialTronSolidity(address, 0, false, tc.header, tc.key, wallet)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := node.SolidifiedHead(ctx); err != nil {
			t.Fatal(err)
		}
		if sent := spy.last(tc.sentAs); sent != tc.key {
			t.Fatalf("header %q: the call carried key %q as %s, want %q", tc.header, sent, tc.sentAs, tc.key)
		}
		if tc.sentAs != "tron-pro-api-key" && spy.last("tron-pro-api-key") != "" {
			t.Fatalf("header %q: the key also went out as TRON-PRO-API-KEY", tc.header)
		}
	}

	secure, err := treasuryreaders.DialTronSolidity(address, 0, true, "", "", wallet)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := secure.SolidifiedHead(ctx); err == nil || !strings.Contains(err.Error(), "handshake") {
		t.Fatalf("a TLS client against a plaintext server = %v, want the handshake refused", err)
	}

	limited, err := treasuryreaders.DialTronSolidity(address, 0.5, false, "", "", wallet)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := limited.SolidifiedHead(ctx); err != nil {
		t.Fatal(err)
	}
	soon, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	// Held to its deadline, never sent: the limiter reserves, as the HTTP clients' does (httpclient.AwaitToken).
	if _, err := limited.SolidifiedHead(soon); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a second call inside the 2 s interval = %v, want the limiter to hold it to its deadline", err)
	}
}

// Under TLS the node's own address, where TronGrid serves both services (443); in plaintext java-tron's 50061, TronGrid
// mainnet's 50052, whatever port; a configured address wins.
func TestTheTronReaderReadsTheNodesSolidityPort(t *testing.T) {
	t.Parallel()
	on, off := true, false
	for _, tc := range []struct {
		mode                 config.Mode
		tls                  *bool
		node, solidity, want string
	}{
		{config.ModeTestnet, nil, "", "", "grpc.nile.trongrid.io:50061"},
		{config.ModeMainnet, nil, "", "", "grpc.trongrid.io:443"},
		{config.ModeMainnet, nil, "10.0.3.9:50051", "", "10.0.3.9:50061"},
		{config.ModeTestnet, nil, "[::1]:50051", "", "[::1]:50061"},
		{config.ModeTestnet, nil, "tron-node", "", "tron-node:50061"},
		{config.ModeMainnet, nil, "10.0.3.9:50051", "10.0.3.10:50071", "10.0.3.10:50071"},
		{config.ModeMainnet, &on, "grpc.trongrid.io:443", "", "grpc.trongrid.io:443"},
		{config.ModeMainnet, &on, "10.0.3.9:443", "", "10.0.3.9:443"},
		{config.ModeTestnet, &on, "tron.example.net:443", "", "tron.example.net:443"},
		{config.ModeMainnet, &off, "grpc.trongrid.io:50051", "", "grpc.trongrid.io:50052"},
		{config.ModeMainnet, &off, "GRPC.TronGrid.io:443", "", "GRPC.TronGrid.io:50052"},
		{config.ModeMainnet, &off, "grpc.trongrid.io", "", "grpc.trongrid.io:50052"},
		{config.ModeTestnet, &off, "grpc.nile.trongrid.io:50051", "", "grpc.nile.trongrid.io:50061"},
	} {
		chain := &tronChain{cfg: tronConfig{
			Mode: tc.mode, NodeTLS: tc.tls, NodeAddress: tc.node, SolidityNodeAddress: tc.solidity,
		}}
		if got := chain.solidityNodeAddress(); got != tc.want {
			t.Fatalf("%s, TLS %v, node %q, solidity %q: reads %q, want %q",
				tc.mode, tc.tls != nil && *tc.tls, tc.node, tc.solidity, got, tc.want)
		}
	}
}

// Unset, TLS goes where mainnet refuses plaintext, so the defaults compose; anywhere else unset stays plaintext.
func TestTronNodeTLSFollowsTheEndpointUnlessSet(t *testing.T) {
	t.Parallel()
	on, off := true, false
	for _, tc := range []struct {
		mode config.Mode
		tls  *bool
		node string
		want bool
	}{
		{config.ModeMainnet, nil, "", true},
		{config.ModeMainnet, nil, "tron.example.net:443", true},
		{config.ModeMainnet, nil, "10.0.3.9:50051", false},
		{config.ModeMainnet, nil, "localhost:50051", false},
		{config.ModeTestnet, nil, "", false},
		{config.ModeTestnet, nil, "tron.example.net:443", false},
		{config.ModeMainnet, &off, "grpc.trongrid.io:443", false},
		{config.ModeTestnet, &on, "10.0.3.9:50051", true},
	} {
		chain := &tronChain{cfg: tronConfig{Mode: tc.mode, NodeTLS: tc.tls, NodeAddress: tc.node}}
		if got := chain.nodeTLS(); got != tc.want {
			t.Fatalf("%s, TRON_NODE_TLS %v, node %q: TLS %v, want %v", tc.mode, tc.tls, tc.node, got, tc.want)
		}
	}
}

// The reader's connection passes the wallet's transport gate too.
func TestTronInitGatesTheSolidityConnection(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	chain := &tronChain{cfg: tronConfig{
		Mnemonic: mainnetTestMnemonic, NodeAddress: "127.0.0.1:50051", SolidityNodeAddress: "grpc.trongrid.io:50052",
	}}
	_, err := chain.Init(Deps{
		Context: context.Background(), Mode: config.ModeMainnet, DB: db, Repos: repositories.NewRepositories(db),
	})
	if err == nil || !strings.Contains(err.Error(), "TRON_SOLIDITY_NODE_ADDRESS") ||
		!strings.Contains(err.Error(), "TRON_NODE_TLS=true") {
		t.Fatalf("mainnet plaintext to a public solidity endpoint = %v, want it refused by name", err)
	}
}
