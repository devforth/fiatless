package chains

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
	"gorm.io/gorm"
)

const evmSepoliaChainID = 11155111

// Real headers: the source hashes the header itself and ignores a reported hash.
// The chain id is mixed into the state root so two networks never share block hashes.
func evmCompositionHeaderFor(chainID, number int64) *types.Header {
	parent := common.Hash{}
	if number > 0 {
		parent = evmCompositionHeaderFor(chainID, number-1).Hash()
	}
	return &types.Header{
		ParentHash: parent, UncleHash: types.EmptyUncleHash,
		Root: common.BigToHash(big.NewInt(chainID)), TxHash: types.EmptyTxsHash,
		ReceiptHash: types.EmptyReceiptsHash,
		Difficulty:  big.NewInt(0), Number: big.NewInt(number),
		GasLimit: 30_000_000, GasUsed: 0,
		// Fixed, not time.Now(): a moving timestamp gives one header two hashes.
		Time: 1_700_000_000, Extra: []byte{}, BaseFee: big.NewInt(7),
	}
}

func evmCompositionNode(t *testing.T) string {
	return evmCompositionNodeFor(t, evmSepoliaChainID)
}

func evmCompositionNodeFor(t *testing.T, chainID int64) string {
	t.Helper()
	head := &atomic.Int64{}
	head.Store(100)
	return evmCompositionNodeAt(t, chainID, head)
}

// Serves whatever head the test stores last, so a scanner has new blocks to read.
func evmCompositionNodeAt(t *testing.T, chainID int64, tip *atomic.Int64) string {
	t.Helper()
	return evmCompositionNodeWithOracle(t, chainID, tip, "0x")
}

// oracleCode is the GasPriceOracle predeploy's code; every other account has none.
func evmCompositionNodeWithOracle(t *testing.T, chainID int64, tip *atomic.Int64, oracleCode string) string {
	t.Helper()
	block := func(number int64) map[string]any {
		encoded, err := json.Marshal(evmCompositionHeaderFor(chainID, number))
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
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string          `json:"method"`
			Params []any           `json:"params"`
			ID     json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		head := tip.Load()
		var result any
		switch request.Method {
		case "eth_chainId":
			result = "0x" + strconv.FormatInt(chainID, 16)
		case "eth_blockNumber":
			result = "0x" + strconv.FormatInt(head, 16)
		case "eth_getBlockByNumber":
			result = block(evmRequestedHeight(request.Params, head))
		case "eth_getBlockByHash":
			result = block(head)
		case "eth_getCode":
			result = "0x"
			if account, ok := request.Params[0].(string); ok &&
				strings.EqualFold(account, chainevm.GasPriceOracleAddress.Hex()) {
				result = oracleCode
			}
		default:
			result = nil
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": request.ID, "result": result,
		})
	}))
	t.Cleanup(node.Close)
	return node.URL
}

func evmRequestedHeight(params []any, head int64) int64 {
	if len(params) == 0 {
		return head
	}
	tag, ok := params[0].(string)
	if !ok {
		return head
	}
	switch tag {
	case "latest", "safe", "finalized", "pending":
		return head
	}
	height, err := strconv.ParseInt(strings.TrimPrefix(tag, "0x"), 16, 64)
	if err != nil {
		return head
	}
	return height
}

// Without it Provision would call the real api.etherscan.io.
func evmCompositionIndexer(t *testing.T) string {
	t.Helper()
	url, _ := evmCompositionIndexerDisagreeing(t)
	return url
}

// Etherscan answers a bad key with HTTP 200 and a NOTOK envelope: a permanent fault that looks normal.
func evmCompositionIndexerDisagreeing(t *testing.T) (string, *atomic.Bool) {
	t.Helper()
	rejectKey := &atomic.Bool{}
	indexer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		if rejectKey.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "0", "message": "NOTOK", "result": "Invalid API Key",
			})
			return
		}
		if query.Get("module") != "proxy" {
			// Etherscan's empty answer is status "0", "No transactions found".
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "0", "message": "No transactions found", "result": []any{},
			})
			return
		}
		tag := query.Get("tag")
		height, err := strconv.ParseInt(strings.TrimPrefix(tag, "0x"), 16, 64)
		if err != nil {
			t.Errorf("the indexer was asked for a non-numeric block %q", tag)
		}
		// Honours chainid: a stub ignoring it would confirm any boundary for any network.
		chainID, err := strconv.ParseInt(query.Get("chainid"), 10, 64)
		if err != nil {
			t.Errorf("the indexer was asked without a chain id: %q", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": 1,
			"result": map[string]any{
				"number": tag,
				"hash":   evmCompositionHeaderFor(chainID, height).Hash().Hex(),
			},
		})
	}))
	t.Cleanup(indexer.Close)
	return indexer.URL, rejectKey
}

func provisionEVMChain(
	t *testing.T, db *gorm.DB, nodeURL string, overrides map[string]string,
) (*evmChain, error) {
	t.Helper()
	chain := loadEVMChain(t, db, nodeURL, overrides, config.ModeTestnet)
	return chain, chain.Provision(context.Background())
}

// Stops before Provision: mainnet needs the custody binding and canonical config seeded in between.
func loadEVMChain(
	t *testing.T, db *gorm.DB, nodeURL string, overrides map[string]string, mode config.Mode,
) *evmChain {
	t.Helper()
	environment := map[string]string{
		"ETHEREUM_WALLET_MNEMONIC":        dynamicTestMnemonic,
		"ETHEREUM_NODE_URL":               nodeURL,
		"ETHEREUM_RPS":                    "50",
		"ETHERSCAN_API_KEY":               "composition-test-key",
		"ETHERSCAN_BASE_URL":              evmCompositionIndexer(t),
		"EVM_CANONICAL_TERMINAL_VERIFIER": "provider_boundary_block",
	}
	if mode == config.ModeMainnet {
		environment["ETHEREUM_WALLET_MNEMONIC"] = mainnetTestMnemonic
	}
	for name, value := range overrides {
		environment[name] = value
	}
	chain := &evmChain{}
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: chain.Config(), Lookuper: envconfig.MapLookuper(environment),
	}); err != nil {
		t.Fatalf("process EVM configuration: %v", err)
	}
	enabled, err := chain.Init(Deps{
		Context: context.Background(), Mode: mode,
		DB: db, Repos: repositories.NewRepositories(db),
		DynamicEVMAdmissionTimeout: 5 * time.Second,
	})
	if err != nil || !enabled {
		t.Fatalf("initialize the EVM chain: enabled=%v err=%v", enabled, err)
	}
	return chain
}

func TestEVMProvisionComposesItsCanonicalRuntime(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	chain, err := provisionEVMChain(t, db, evmCompositionNode(t), nil)
	if err != nil {
		t.Fatalf("provision testnet EVM: %v", err)
	}
	networkID := constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	var identity models.ChainRuntimeIdentity
	if err := db.First(&identity, "blockchain_id = ?", networkID).Error; err != nil {
		t.Fatalf("load the provisioned EVM runtime identity: %v", err)
	}
	if identity.Namespace != "eip155" ||
		identity.Reference != strconv.Itoa(evmSepoliaChainID) {
		t.Fatalf("EVM CAIP-2 identity = %s:%s, want eip155:%d",
			identity.Namespace, identity.Reference, evmSepoliaChainID)
	}
	if chain.bundle == nil {
		t.Fatal("Provision composed no canonical EVM runtime")
	}
	requireTask(t, taskNames(chain), "canonical-evm-history-backfill")
	if err := chain.ValidateTasks(chain.Tasks()); err != nil {
		t.Fatalf("the composed schedule failed its own coverage check: %v", err)
	}
}

const evmBSCTestnetChainID = 97

// Two networks: at length 1 a first-element bug and a whole-set bug are the same program.
func TestEVMProvisionComposesEveryConfiguredNetwork(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)

	chain, err := provisionEVMChain(t, db, evmCompositionNode(t), map[string]string{
		"BSC_WALLET_MNEMONIC": dynamicTestMnemonic,
		"BSC_NODE_URL":        evmCompositionNodeFor(t, evmBSCTestnetChainID),
		"BSC_RPS":             "50",
	})
	if err != nil {
		t.Fatalf("provision Ethereum and BSC together: %v", err)
	}

	networks := map[uuid.UUID]int64{
		constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia): evmSepoliaChainID,
		constants.GetBSCBlockchainID(models.BSCTestnet):                  evmBSCTestnetChainID,
	}
	for networkID, chainID := range networks {
		var identity models.ChainRuntimeIdentity
		if err := db.First(&identity, "blockchain_id = ?", networkID).Error; err != nil {
			t.Fatalf("network %s (chain %d) was never provisioned: %v",
				networkID, chainID, err)
		}
		if identity.Namespace != "eip155" ||
			identity.Reference != strconv.FormatInt(chainID, 10) {
			t.Fatalf("network %s identity = %s:%s, want eip155:%d",
				networkID, identity.Namespace, identity.Reference, chainID)
		}
	}

	profiles := map[uuid.UUID]string{
		constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia): ethereumEnvSignerProfile,
		constants.GetBSCBlockchainID(models.BSCTestnet):                  bscEnvSignerProfile,
	}
	for networkID, profile := range profiles {
		var bindings []models.ChainSignerBinding
		if err := db.Find(&bindings, "blockchain_id = ?", networkID).Error; err != nil {
			t.Fatalf("read the signer bindings of %s: %v", networkID, err)
		}
		if len(bindings) != 1 || bindings[0].SignerProfile != profile {
			t.Fatalf("network %s carries %d signer bindings, want one under %q: %+v",
				networkID, len(bindings), profile, bindings)
		}
	}

	published := make(map[uuid.UUID]int)
	for _, capability := range chain.PublicAssetCapabilities() {
		published[capability.NetworkID]++
	}
	for networkID, chainID := range networks {
		// Native and ERC-20, per network.
		if published[networkID] != 2 {
			t.Fatalf("network %s (chain %d) published %d capabilities, want 2; a "+
				"provisioned network no merchant can see is not composed",
				networkID, chainID, published[networkID])
		}
	}
	if err := chain.ValidateTasks(chain.Tasks()); err != nil {
		t.Fatalf("the two-network schedule failed its own coverage check: %v", err)
	}
}

func TestEVMProvisionPublishesItsERC20CapabilityHonestly(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	chain, err := provisionEVMChain(t, db, evmCompositionNode(t), nil)
	if err != nil {
		t.Fatalf("provision testnet EVM: %v", err)
	}

	networkID := constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	native := capabilityFor(t, chain, models.AssetStandardNative)
	erc20 := capabilityFor(t, chain, models.AssetStandardEVMERC20)
	requireCapabilityNetwork(t, networkID, native, erc20)

	// Unlike SPL, an ERC-20 transfer needs no per-asset account first.
	if !native.DepositEnabled || !erc20.DepositEnabled {
		t.Fatalf("a composed EVM runtime advertised no deposit: native=%v erc20=%v",
			native.DepositEnabled, erc20.DepositEnabled)
	}
	if native.WithdrawalEnabled || erc20.WithdrawalEnabled {
		t.Fatalf("no outbound policy was configured but withdrawal was advertised: "+
			"native=%v erc20=%v", native.WithdrawalEnabled, erc20.WithdrawalEnabled)
	}
	if native.SweepEnabled || erc20.SweepEnabled {
		t.Fatalf("no sweep lane was composed but consolidation was advertised: "+
			"native=%v erc20=%v", native.SweepEnabled, erc20.SweepEnabled)
	}
}

func TestEVMRefusesAnIndexerThatHoldsAnotherBlock(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	indexer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tag := r.URL.Query().Get("tag")
		w.Header().Set("Content-Type", "application/json")
		// A well-formed answer for a DIFFERENT chain's block of the same height.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": 1,
			"result": map[string]any{"number": tag, "hash": "0x" + strings.Repeat("ee", 32)},
		})
	}))
	t.Cleanup(indexer.Close)

	_, err := provisionEVMChain(t, db, evmCompositionNode(t), map[string]string{
		"ETHERSCAN_BASE_URL": indexer.URL,
	})
	if err == nil || !strings.Contains(err.Error(), "terminal coverage is unavailable") {
		t.Fatalf("provisioning against a lagging indexer = %v, want the coverage refusal", err)
	}
	var checkpoints int64
	if err := db.Raw(`SELECT count(*) FROM chain_sync_checkpoints`).Scan(&checkpoints).Error; err != nil {
		t.Fatalf("count checkpoints: %v", err)
	}
	if checkpoints != 0 {
		t.Fatalf("the refused runtime left %d checkpoints behind", checkpoints)
	}
}
