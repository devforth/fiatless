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

// evmSepoliaChainID is the network the built-in Ethereum configuration serves on
// testnet. The stub node must claim it, because admission refuses a node whose
// eth_chainId does not match the network being composed.
const evmSepoliaChainID = 11155111

// evmCompositionHeader builds the header for one height. The canonical source
// computes a block's hash from the header itself rather than trusting the
// "hash" field a node reports, so the fixture must serve real headers: an
// invented hash would be ignored and the frozen boundary would never match what
// the indexer is asked to confirm.
func evmCompositionHeader(number int64) *types.Header {
	return evmCompositionHeaderFor(evmSepoliaChainID, number)
}

// evmCompositionHeaderFor gives every chain its own block hashes by mixing the
// chain id into the state root.
//
// Two networks serving byte-identical headers would make a cross-chain mix-up
// invisible: the boundary Provision froze on one chain would verify against the
// other chain's indexer answer, and the fixture would agree with a composition
// that had confused them.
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
		// Fixed, not time.Now(): the node and the indexer must agree on the hash,
		// and a header whose timestamp moves between two calls has two hashes.
		Time: 1_700_000_000, Extra: []byte{}, BaseFee: big.NewInt(7),
	}
}

// evmCompositionNode answers the reads a canonical EVM start-up makes: the
// chain-ID admission probe and the finality-tag preflight the source performs
// before any checkpoint is written.
func evmCompositionNode(t *testing.T) string {
	return evmCompositionNodeFor(t, evmSepoliaChainID)
}

// evmCompositionNodeFor is the same stub bound to one exact chain id. Admission
// refuses a node whose eth_chainId does not match the network being composed,
// so a second network needs its own node rather than a second URL for this one.
func evmCompositionNodeFor(t *testing.T, chainID int64) string {
	t.Helper()
	const head = int64(100)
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

// evmRequestedHeight resolves the block a request names. The finality tags all
// resolve to the head here: this fixture is about composition, not about the
// distance between safe, finalized and latest.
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

// evmCompositionIndexer stands in for Etherscan v2. Provision asks it to prove
// terminal coverage of the frozen boundary before it will call any history
// stream terminal, so a composition test that did not stand one up would reach
// out to the real api.etherscan.io.
func evmCompositionIndexer(t *testing.T) string {
	t.Helper()
	url, _ := evmCompositionIndexerDisagreeing(t)
	return url
}

// evmCompositionIndexerDisagreeing also hands back a switch that makes the
// indexer reject the API key.
//
// Etherscan answers a bad key with HTTP 200 and a NOTOK envelope, so it is a
// PERMANENT provider fault that looks like an ordinary response — the shape an
// expired or rotated key produces in production. It is also the fault whose
// repair is unambiguously an operator action, which is what the resume path is
// for.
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
			// An address with no history. "No transactions found" is Etherscan's
			// empty answer, and it is the case worth composing against: the lane
			// finding nothing and the lane never running look identical outside.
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
		// Etherscan V2 is one endpoint for every chain, keyed by `chainid`. The
		// stub honours it for the same reason the real one must: answering from
		// the wrong chain's history is precisely the confusion the boundary
		// verifier exists to catch, and a stub that ignored the parameter would
		// confirm any boundary any network asked about.
		chainID, err := strconv.ParseInt(query.Get("chainid"), 10, 64)
		if err != nil {
			t.Errorf("the indexer was asked without a chain id: %q", r.URL.RawQuery)
		}
		// The block the node froze, not one of the indexer's own invention: the
		// verifier exists to prove the indexer holds the SAME block.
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

// provisionEVMChain runs the real startup sequence for the built-in Ethereum
// network: environment through envconfig, Init with a real wallet manager, then
// Provision against a real database and a real HTTP node.
func provisionEVMChain(
	t *testing.T, db *gorm.DB, nodeURL string, overrides map[string]string,
) (*evmChain, error) {
	t.Helper()
	chain := loadEVMChain(t, db, nodeURL, overrides, config.ModeTestnet)
	return chain, chain.Provision(context.Background())
}

// loadEVMChain stops one step short of Provision and takes the process mode
// explicitly. Mainnet needs both halves of that seam: the custody binding must
// exist before Provision (admitDynamicSignerBindings refuses to create one on
// mainnet), and so must the canonical configuration Provision deliberately does
// NOT seed on mainnet.
func loadEVMChain(
	t *testing.T, db *gorm.DB, nodeURL string, overrides map[string]string, mode config.Mode,
) *evmChain {
	t.Helper()
	environment := map[string]string{
		"ETHEREUM_WALLET_MNEMONIC": dynamicTestMnemonic,
		"ETHEREUM_NODE_URL":        nodeURL,
		"ETHEREUM_RPS":             "50",
		"EVM_CANONICAL_ENABLED":    "true",
		// The canonical history lane needs an indexer for candidate hashes; the
		// node still supplies every value that reaches money.
		"ETHERSCAN_API_KEY":  "composition-test-key",
		"ETHERSCAN_BASE_URL": evmCompositionIndexer(t),
		// The only shipped verifier, and an explicit opt-in by design.
		"EVM_CANONICAL_TERMINAL_VERIFIER": "provider_boundary_block",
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

// TestEVMProvisionComposesItsCanonicalRuntime is R0's positive composition case
// for EVM: env → Init → Provision, nothing injected and no row hand-seeded that
// production does not write itself.
//
// The four other families seed their own canonical configuration in Provision
// through provisioning.Seed. If EVM does not, the runtime it composes cannot
// start on any deployment — NewBundle reads an immutable CAIP-2 identity row
// before it does anything else — and every EVM test that passes today does so
// because its fixture wrote that row by hand.
func TestEVMProvisionComposesItsCanonicalRuntime(t *testing.T) {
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

// evmBSCTestnetChainID is BSC's testnet chain id. Its stub node must claim it
// for the same reason Ethereum's must claim Sepolia's.
const evmBSCTestnetChainID = 97

// TestEVMProvisionComposesEveryConfiguredNetwork is the clause the single-network
// test cannot reach: "each" (R0).
//
// One evmChain composes MANY networks, and every capability, seed and admission
// it performs loops over the manager registry. A test that configures one
// network exercises those loops at length 1, where a first-element bug and a
// whole-set bug are the same program. Replacing
// canonicalSeedNetworks() with canonicalSeedNetworks()[:1] compiled and left the
// entire chains package green before this test existed — a deployment running
// Ethereum and BSC would have had one network silently unprovisioned, and since
// NewBundle reads the CAIP-2 identity row that seed writes, that network's whole
// runtime is absent while the process reports healthy.
//
// The registry is a MAP, so [:1] keeps a different network each run. Asserting
// both identities is what makes the failure deterministic.
func TestEVMProvisionComposesEveryConfiguredNetwork(t *testing.T) {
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

	// Init admits each built-in's custody binding before its wallet manager
	// writes a row, and nothing above reads that binding: with the admission
	// dropped from addBuiltinEVM every assertion so far still passed.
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

	// The published capability is the other half. A network can be seeded and
	// still never appear to a merchant, and the capability loop is keyed on the
	// bundle's network set rather than on what was seeded.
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

// TestEVMProvisionPublishesItsERC20CapabilityHonestly is the last of the three
// token standards that had no assertion on a published capability (R0).
//
// TestEVMProvisionComposesEveryConfiguredNetwork counts two capabilities per
// network, which proves the ERC-20 row exists. It says nothing about what the
// row claims, and the flags are what the merchant API intersects with the
// database before it will create a deposit wallet or a withdrawal.
func TestEVMProvisionPublishesItsERC20CapabilityHonestly(t *testing.T) {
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

	// A canonical EVM runtime ingests ERC-20 transfers to a deposit wallet with
	// no per-asset setup, so the deposit is honest for both standards — unlike
	// Solana's SPL, which needs an associated token account first.
	if !native.DepositEnabled || !erc20.DepositEnabled {
		t.Fatalf("a composed EVM runtime advertised no deposit: native=%v erc20=%v",
			native.DepositEnabled, erc20.DepositEnabled)
	}
	if native.WithdrawalEnabled || erc20.WithdrawalEnabled {
		t.Fatalf("no outbound policy was configured but withdrawal was advertised: "+
			"native=%v erc20=%v", native.WithdrawalEnabled, erc20.WithdrawalEnabled)
	}
	// EVM_SWEEP_ENABLED is unset, so no lane exists for either standard. The
	// asset-granular half of this — an ERC-20 the sweep policy does not name —
	// is held by refuseUnpolicedSweepAssets, which refuses the composition
	// outright rather than letting the capability disagree with the planner.
	if native.SweepEnabled || erc20.SweepEnabled {
		t.Fatalf("no sweep lane was composed but consolidation was advertised: "+
			"native=%v erc20=%v", native.SweepEnabled, erc20.SweepEnabled)
	}
}

// TestEVMRefusesAnIndexerThatHoldsAnotherBlock is the negative half, at the one
// gate that decides whether imported history may ever be called terminal.
//
// The indexer names WHICH transactions to fetch; the node supplies every value
// that reaches money. An indexer that has not caught up to the frozen boundary
// therefore cannot be distinguished from one that has, except by asking it for
// that exact block — so if the check is skipped, a wallet is marked
// synchronized against an index that never listed its deposits, and nothing
// anywhere reports a problem.
func TestEVMRefusesAnIndexerThatHoldsAnotherBlock(t *testing.T) {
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
