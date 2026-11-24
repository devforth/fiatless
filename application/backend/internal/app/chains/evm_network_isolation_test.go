package chains

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	evm_wallet "fiatless/internal/wallets/evm"
	eth_client "fiatless/pkg/blockchains/ethereum/utils/client"
	"fiatless/pkg/registry"
	"fiatless/pkg/wallet"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
	"gorm.io/gorm"
)

const (
	isolatedHealthyChainID int64 = 80002
	isolatedFailingChainID int64 = 80003

	isolatedHealthyPrefetchDepth = 12
)

// Two dynamic networks through real Init and Provision: one that cannot compose must not take the other with it.
func TestAnEVMNetworkThatCannotComposeIsLeftOutAndTheOtherScans(t *testing.T) {
	t.Run("its node is down at boot", func(t *testing.T) {
		networks := newIsolatedEVMNetworks(t)
		networks.failingDown.Store(true)
		chain := networks.boot(t, nil)
		networks.requireOnlyTheHealthyOneComposes(t, chain)
		networks.requireLeftOut(t, chain, "dynamic EVM node identity preflight failed")
		// Admission comes before custody, so the network left out wrote nothing.
		if bindings := countRows(t, networks.db, "chain_signer_bindings", networks.failing); bindings != 0 {
			t.Fatalf("the network left out at admission wrote %d signer bindings", bindings)
		}
		if checkpoints := countRows(t, networks.db, "chain_sync_checkpoints", networks.failing); checkpoints != 0 {
			t.Fatalf("the network left out at admission has %d checkpoints", checkpoints)
		}
	})

	t.Run("its node dies before provisioning", func(t *testing.T) {
		networks := newIsolatedEVMNetworks(t)
		// Payouts off, so nothing but the network set itself can notice a network that stayed in.
		chain := networks.boot(t, map[string]string{
			"EVM_OUTBOUND_ENABLED": "false", "EVM_OUTBOUND_POLICIES_JSON": "",
		})
		networks.failingDown.Store(true)
		networks.requireOnlyTheHealthyOneComposes(t, chain)
		networks.requireLeftOut(t, chain, "node identity")
		if checkpoints := countRows(t, networks.db, "chain_sync_checkpoints", networks.failing); checkpoints != 0 {
			t.Fatalf("the network left out at provisioning has %d checkpoints", checkpoints)
		}
	})

	t.Run("an operator halted it", func(t *testing.T) {
		networks := newIsolatedEVMNetworks(t)
		if err := networks.boot(t, nil).Provision(context.Background()); err != nil {
			t.Fatalf("provision both networks on the first boot: %v", err)
		}
		if err := networks.db.Exec(`
			UPDATE chain_sync_checkpoints
			   SET halted_at = clock_timestamp(), halt_reason = 'operator investigation'
			 WHERE blockchain_id = ?`, networks.failing).Error; err != nil {
			t.Fatalf("halt the failing network: %v", err)
		}
		// Kept as a running process keeps it: composed, its scanner refusing the checkpoint until clear-halt.
		restarted := networks.boot(t, nil)
		if err := restarted.Provision(context.Background()); err != nil {
			t.Fatalf("a halted network stopped the restart: %v", err)
		}
		if failures := restarted.NetworkFailures(); len(failures) != 0 {
			t.Fatalf("the restart left out %v", failures)
		}
		if got := restarted.RuntimeBlockchainIDs(); len(got) != 2 {
			t.Fatalf("runtime networks = %v, want both", got)
		}
		live, ok := taskNamed(restarted.Tasks(), "canonical-evm-live-"+networks.failing.String())
		if !ok {
			t.Fatal("the halted network schedules no live scanner, so clear-halt could not resume it")
		}
		if err := live.Do(context.Background()); !errors.Is(err, scan.ErrHalted) {
			t.Fatalf("the halted network's scan = %v, want the scanner's refusal", err)
		}
		var halted int64
		if err := networks.db.Raw(`
			SELECT count(*) FROM chain_sync_checkpoints
			 WHERE blockchain_id = ? AND halted_at IS NOT NULL`, networks.failing,
		).Scan(&halted).Error; err != nil {
			t.Fatal(err)
		}
		if halted != 1 {
			t.Fatal("the restart cleared or replaced the operator's halt")
		}
	})

	// Only a failure the runtime pins on one network leaves that network out.
	t.Run("a chain-wide refusal stays the chain's", func(t *testing.T) {
		networks := newIsolatedEVMNetworks(t)
		chain := networks.boot(t, map[string]string{"EVM_HISTORY_MAXIMUM_ATTEMPTS": "5000"})
		err := chain.Provision(context.Background())
		if err == nil || !strings.Contains(err.Error(), "EVM_HISTORY_MAXIMUM_ATTEMPTS, the history maximum attempts") {
			t.Fatalf("an invalid runtime configuration provisioned = %v, want its refusal", err)
		}
		if failures := chain.NetworkFailures(); len(failures) != 0 {
			t.Fatalf("a chain-wide refusal was blamed on a network: %v", failures)
		}
	})
}

// A chain-wide setting fails every network, and each is reported with it: no one network is blamed alone.
func TestAChainWideVerifierRefusalReportsEveryNetwork(t *testing.T) {
	networks := newIsolatedEVMNetworks(t)
	chain := networks.boot(t, map[string]string{"EVM_CANONICAL_TERMINAL_VERIFIER": ""})
	if err := chain.Provision(context.Background()); !errors.Is(err, errNoEVMNetworkRemains) {
		t.Fatalf("Provision without a terminal verifier = %v, want no network left to compose", err)
	}
	failures := chain.NetworkFailures()
	if len(failures) != 2 {
		t.Fatalf("failures = %v, want both networks reported", failures)
	}
	for _, chainID := range []int64{isolatedHealthyChainID, isolatedFailingChainID} {
		reported := slices.ContainsFunc(failures, func(err error) bool {
			return strings.Contains(err.Error(), fmt.Sprintf("network eip155:%d:", chainID)) &&
				strings.Contains(err.Error(), "EVM_CANONICAL_TERMINAL_VERIFIER")
		})
		if !reported {
			t.Fatalf("eip155:%d is not reported with the verifier refusal: %v", chainID, failures)
		}
	}
	if got := chain.RuntimeBlockchainIDs(); len(got) != 0 {
		t.Fatalf("networks %v still run without a terminal verifier", got)
	}
}

// A network's own node client and indexer are checked alone: missing either leaves out that network only.
func TestCanonicalNetworksLeaveOutOnlyTheNetworkThatCannotCompose(t *testing.T) {
	node, err := eth_client.NewRestrictedEthereumClient("http://127.0.0.1:1", 1, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.Close)
	chain := &evmChain{
		cfg: evmConfig{
			Mode: config.ModeTestnet, CanonicalTerminalVerifier: "provider_boundary_block",
			EtherscanAPIKey: "composition-test-key", EtherscanRPS: 1,
		},
		registry:        registry.NewRegistry(),
		builtinChainIDs: map[int64]bool{evmSepoliaChainID: true, 97: true},
		dynamicIndexer:  map[int64]evmIndexerMeta{},
		canonicalRPC:    map[int64]*eth_client.EthereumClient{evmSepoliaChainID: node, isolatedHealthyChainID: node},
	}
	sepolia := constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	for chainID, blockchainID := range map[int64]uuid.UUID{
		evmSepoliaChainID: sepolia, 97: constants.GetBSCBlockchainID(models.BSCTestnet),
		isolatedHealthyChainID: uuid.New(),
	} {
		if err := chain.registry.RegisterEVMManager(chainID, evm_wallet.NewWalletManager(
			wallet.NewBIP44KeyGenerator(dynamicTestMnemonic, ""), nil, blockchainID, 60,
		)); err != nil {
			t.Fatal(err)
		}
	}

	networks, err := chain.canonicalNetworks()
	if err != nil {
		t.Fatalf("canonicalNetworks = %v, want the composable network kept", err)
	}
	if len(networks) != 1 || networks[0].BlockchainID != sepolia {
		t.Fatalf("networks = %+v, want only Sepolia", networks)
	}
	if got := chain.RuntimeBlockchainIDs(); len(got) != 1 || got[0] != sepolia {
		t.Fatalf("still registered: %v, want only Sepolia", got)
	}
	for chainID, reason := range map[int64]string{
		97: "no raw node client", isolatedHealthyChainID: "no resolved indexer profile",
	} {
		reported := slices.ContainsFunc(chain.NetworkFailures(), func(err error) bool {
			return strings.Contains(err.Error(), fmt.Sprintf("network eip155:%d:", chainID)) &&
				strings.Contains(err.Error(), reason)
		})
		if !reported {
			t.Fatalf("eip155:%d is not reported for %q: %v", chainID, reason, chain.NetworkFailures())
		}
	}
}

// Over the cap no row is admitted, since which to keep would be arbitrary; nothing fails the chain.
func TestTooManyDynamicNetworksAreLeftOutTogether(t *testing.T) {
	networks := newIsolatedEVMNetworks(t)
	chain := &evmChain{cfg: evmConfig{CanonicalEnabled: true}}
	enabled, err := chain.Init(Deps{
		Context: context.Background(), Mode: config.ModeTestnet,
		DB: networks.db, Repos: repositories.NewRepositories(networks.db),
		DynamicEVMProfiles: networks.catalog, DynamicEVMAdmissionTimeout: 5 * time.Second,
		DynamicEVMMaxNetworks: 1, DynamicEVMAllowPrivateRPC: true,
	})
	if err != nil || enabled {
		t.Fatalf("Init over the cap: enabled=%v err=%v, want every dynamic network left out", enabled, err)
	}
	failures := chain.NetworkFailures()
	if len(failures) != 2 {
		t.Fatalf("failures = %v, want both dynamic networks", failures)
	}
	for _, failure := range failures {
		if !strings.Contains(failure.Error(), "exceeds configured maximum 1") {
			t.Fatalf("failure %v does not say why", failure)
		}
	}
}

// A dynamic row claiming a built-in's chain id is refused without taking the built-in out.
func TestARefusedDynamicRowNeverRemovesTheNetworkItClaims(t *testing.T) {
	chain := &evmChain{
		cfg:      evmConfig{Mode: config.ModeMainnet, CanonicalEnabled: true},
		deps:     Deps{DynamicEVMProfiles: dynamicTestProfileCatalog(t, runtimeconfig.DynamicEnvironmentMainnet, 137)},
		registry: registry.NewRegistry(),
	}
	ethereum := constants.GetEthereumBlockchainID(models.EthereumMainnet)
	if err := chain.registry.RegisterEVMManager(1, evm_wallet.NewWalletManager(
		wallet.NewBIP44KeyGenerator(dynamicTestMnemonic, ""), nil, ethereum, 60,
	)); err != nil {
		t.Fatal(err)
	}
	claiming := dynamicTestBlockchain(t, 1, validDynamicMeta(runtimeconfig.DynamicEnvironmentMainnet, 1))
	if reason := refusedDynamicSpec(t, chain, claiming, 1); !strings.Contains(reason, "reserved") {
		t.Fatalf("refused for the wrong reason: %v", reason)
	}
	if chain.registry.GetEVMManagers()[1] == nil {
		t.Fatal("a refused dynamic row removed the running built-in network it claimed")
	}
}

type isolatedEVMNetworks struct {
	db               *gorm.DB
	catalog          *runtimeconfig.DynamicProfileCatalog
	healthy, failing uuid.UUID
	healthyHead      *atomic.Int64
	failingDown      *atomic.Bool
}

func newIsolatedEVMNetworks(t *testing.T) *isolatedEVMNetworks {
	t.Helper()
	networks := &isolatedEVMNetworks{
		db: testutil.NewPostgresDB(t), healthyHead: &atomic.Int64{}, failingDown: &atomic.Bool{},
	}
	networks.healthyHead.Store(100)
	failingHead := &atomic.Int64{}
	failingHead.Store(100)
	networks.healthy = seedDynamicMetaNetworkOn(t, networks.db, isolatedHealthyChainID,
		isolatedNodeProfile(isolatedHealthyChainID))
	networks.failing = seedDynamicMetaNetworkOn(t, networks.db, isolatedFailingChainID,
		isolatedNodeProfile(isolatedFailingChainID))

	t.Setenv("DYNAMIC_PROVISION_MNEMONIC", dynamicTestMnemonic)
	t.Setenv("DYNAMIC_PROVISION_INDEXER_KEY", "isolation-test-key")
	t.Setenv(isolatedRPCEnv(isolatedHealthyChainID),
		evmCompositionNodeAt(t, isolatedHealthyChainID, networks.healthyHead))
	// Carries secrets like a keyed provider URL: no recorded failure may repeat them.
	t.Setenv(isolatedRPCEnv(isolatedFailingChainID),
		switchableEVMNode(t, evmCompositionNodeAt(t, isolatedFailingChainID, failingHead),
			networks.failingDown)+"/rpc-path-secret?key=query-secret")
	networks.catalog = isolatedCatalog(t, evmCompositionIndexer(t))
	return networks
}

// A fresh evmChain over the same database is a restart.
func (n *isolatedEVMNetworks) boot(t *testing.T, overrides map[string]string) *evmChain {
	t.Helper()
	environment := map[string]string{
		"EVM_CANONICAL_ENABLED":           "true",
		"EVM_CANONICAL_TERMINAL_VERIFIER": "provider_boundary_block",
		// Payouts on: the operator's policy for a network left out must not refuse the rest.
		"EVM_OUTBOUND_ENABLED": "true",
		"EVM_OUTBOUND_POLICIES_JSON": "[" + validEVMOutboundPolicyJSON(isolatedHealthyChainID) +
			"," + validEVMOutboundPolicyJSON(isolatedFailingChainID) + "]",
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
		Context: context.Background(), Mode: config.ModeTestnet,
		DB: n.db, Repos: repositories.NewRepositories(n.db),
		DynamicEVMProfiles:         n.catalog,
		DynamicEVMAdmissionTimeout: 5 * time.Second,
		DynamicEVMMaxNetworks:      8,
		DynamicEVMAllowPrivateRPC:  true,
	})
	if err != nil || !enabled {
		t.Fatalf("one network's node took the whole EVM chain down at Init: enabled=%v err=%v",
			enabled, err)
	}
	return chain
}

func (n *isolatedEVMNetworks) requireOnlyTheHealthyOneComposes(t *testing.T, chain *evmChain) {
	t.Helper()
	if err := chain.Provision(context.Background()); err != nil {
		t.Fatalf("one network's failure stopped the other from provisioning: %v", err)
	}
	// Every consumer (addresses, API, workers) reads this set.
	if got := chain.RuntimeBlockchainIDs(); !slices.Equal(got, []uuid.UUID{n.healthy}) {
		t.Fatalf("runtime networks = %v, want only the healthy %s", got, n.healthy)
	}
	for _, capability := range chain.PublicAssetCapabilities() {
		if capability.NetworkID != n.healthy {
			t.Fatalf("a capability was published for %s", capability.NetworkID)
		}
		if !capability.ClaimsAtNewestRevision {
			t.Fatalf("the EVM %s capability says its claim waits only for the payout's own revision", capability.Standard)
		}
	}
	scheduled := chain.Tasks()
	if err := chain.ValidateTasks(scheduled); err != nil {
		t.Fatalf("the surviving schedule failed its own coverage check: %v", err)
	}
	for _, task := range scheduled {
		if strings.Contains(task.Name, n.failing.String()) {
			t.Fatalf("task %s was scheduled for the network left out", task.Name)
		}
	}
	live, ok := taskNamed(scheduled, "canonical-evm-live-"+n.healthy.String())
	if !ok {
		t.Fatal("the healthy network schedules no live scanner")
	}
	before := checkpointNextPosition(t, n.db, n.healthy)
	n.healthyHead.Add(3)
	if err := live.Do(context.Background()); err != nil {
		t.Fatalf("scan the healthy network: %v", err)
	}
	if after := checkpointNextPosition(t, n.db, n.healthy); after != before+3 {
		t.Fatalf("the healthy network's checkpoint went %d -> %d, want the 3 new blocks read",
			before, after)
	}
}

func (n *isolatedEVMNetworks) requireLeftOut(t *testing.T, chain *evmChain, reason string) {
	t.Helper()
	failures := chain.NetworkFailures()
	if len(failures) != 1 {
		t.Fatalf("network failures = %v, want exactly the one network left out", failures)
	}
	text := failures[0].Error()
	if !strings.Contains(text, fmt.Sprintf("eip155:%d", isolatedFailingChainID)) ||
		!strings.Contains(text, reason) {
		t.Fatalf("recorded failure %q does not name eip155:%d and %q",
			text, isolatedFailingChainID, reason)
	}
	for _, secret := range []string{"rpc-path-secret", "query-secret"} {
		if strings.Contains(text, secret) {
			t.Fatalf("the recorded failure, which /readyz serves unauthenticated, leaked %q: %s",
				secret, text)
		}
	}
}

func isolatedNodeProfile(chainID int64) string { return fmt.Sprintf("isolation-node-%d", chainID) }

func isolatedRPCEnv(chainID int64) string { return fmt.Sprintf("ISOLATION_RPC_URL_%d", chainID) }

// One signer and one indexer for both networks; a node profile each.
func isolatedCatalog(t *testing.T, indexerURL string) *runtimeconfig.DynamicProfileCatalog {
	t.Helper()
	signers, err := json.Marshal([]runtimeconfig.DynamicSignerProfileConfig{{
		ID: "dynamic-provision-signer", Environment: "testnet",
		MnemonicEnv: "DYNAMIC_PROVISION_MNEMONIC",
	}})
	if err != nil {
		t.Fatal(err)
	}
	var nodes []runtimeconfig.DynamicNodeProfileConfig
	for _, chainID := range []int64{isolatedHealthyChainID, isolatedFailingChainID} {
		profile := runtimeconfig.DynamicNodeProfileConfig{
			ID: isolatedNodeProfile(chainID), Environment: "testnet", ChainID: chainID,
			Provider: "approved-rpc", RPCURLEnv: isolatedRPCEnv(chainID), RPS: 50,
		}
		if chainID == isolatedHealthyChainID {
			profile.ScannerPrefetchDepth = isolatedHealthyPrefetchDepth
		}
		nodes = append(nodes, profile)
	}
	nodeJSON, err := json.Marshal(nodes)
	if err != nil {
		t.Fatal(err)
	}
	indexers, err := json.Marshal([]runtimeconfig.DynamicIndexerProfileConfig{{
		ID: "dynamic-provision-indexer", Environment: "testnet",
		Provider: "etherscan_v2", BaseURL: indexerURL,
		APIKeyEnv: "DYNAMIC_PROVISION_INDEXER_KEY", RPS: 2,
	}})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := runtimeconfig.ParseDynamicProfileCatalog(
		string(signers), string(nodeJSON), string(indexers), true)
	if err != nil {
		t.Fatalf("parse the dynamic profile catalog: %v", err)
	}
	return catalog
}

// Answers through upstream until the test takes it down.
func switchableEVMNode(t *testing.T, upstream string, down *atomic.Bool) string {
	t.Helper()
	target, err := url.Parse(upstream)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "node unavailable", http.StatusServiceUnavailable)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(node.Close)
	return node.URL
}

func countRows(t *testing.T, db *gorm.DB, table string, blockchainID uuid.UUID) int64 {
	t.Helper()
	var count int64
	if err := db.Table(table).Where("blockchain_id = ?", blockchainID).Count(&count).Error; err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return count
}

func checkpointNextPosition(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) int64 {
	t.Helper()
	var next int64
	if err := db.Raw(
		`SELECT next_position FROM chain_sync_checkpoints WHERE blockchain_id = ?`, blockchainID,
	).Scan(&next).Error; err != nil {
		t.Fatalf("read the checkpoint of %s: %v", blockchainID, err)
	}
	return next
}

// A network the code does not know is refused, never taken for mainnet's chain.
func TestAnUnknownEVMNetworkIsNeverMainnet(t *testing.T) {
	for name, chainID := range map[string]func() int64{
		"Ethereum": func() int64 { return getEVMChainID("goerli") },
		"BSC":      func() int64 { return getBSCChainID("chapel") },
	} {
		func() {
			defer func() {
				if recovered := recover(); recovered == nil || !strings.Contains(fmt.Sprint(recovered), "unknown") {
					t.Errorf("%s: an unknown network was not refused by name: %v", name, recovered)
				}
			}()
			t.Errorf("%s: an unknown network answered chain %d", name, chainID())
		}()
	}
}
