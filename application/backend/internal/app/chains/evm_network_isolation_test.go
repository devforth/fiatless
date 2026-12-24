package chains

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	eth_client "github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/client"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/registry"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/wallet"
	evm_wallet "github.com/devforth/fiatless/application/backend/internal/wallets/evm"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	isolatedHealthyChainID = addedChainID
	isolatedFailingChainID = addedChainID + 1
)

// Two added networks through real Init and Provision: one that cannot compose must not take the other with it.
func TestAnEVMNetworkThatCannotComposeIsLeftOutAndTheOtherScans(t *testing.T) {
	t.Run("its node is down at boot", func(t *testing.T) {
		networks := newIsolatedEVMNetworks(t)
		networks.failingDown.Store(true)
		chain := networks.boot(t, nil)
		networks.requireOnlyTheHealthyOneComposes(t, chain)
		networks.requireLeftOut(t, chain, "the node at EVM_80003_NODE_URL failed its chain id check")
		// Admission comes before custody, so the network left out wrote nothing.
		if bindings := countRows(t, networks.db, "chain_signer_bindings", networks.failing); bindings != 0 {
			t.Fatalf("the network left out at admission wrote %d signer bindings", bindings)
		}
		if checkpoints := countRows(t, networks.db, "chain_sync_checkpoints", networks.failing); checkpoints != 0 {
			t.Fatalf("the network left out at admission has %d checkpoints", checkpoints)
		}
	})

	t.Run("its node serves another chain", func(t *testing.T) {
		networks := newIsolatedEVMNetworks(t)
		t.Setenv("EVM_80003_NODE_URL", evmCompositionNodeFor(t, 137)+"/rpc-path-secret?key=query-secret")
		chain := networks.boot(t, nil)
		networks.requireOnlyTheHealthyOneComposes(t, chain)
		networks.requireLeftOut(t, chain, "EVM RPC chain ID 137 differs from configured 80003; point "+
			"EVM_80003_NODE_URL at a reachable node of chain 80003")
	})

	t.Run("its node dies before provisioning", func(t *testing.T) {
		networks := newIsolatedEVMNetworks(t)
		// Payouts off, so nothing but the network set itself can notice a network that stayed in.
		chain := networks.boot(t, map[string]string{
			"EVM_OUTBOUND_ENABLED": "false",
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
		// Kept as a running process keeps it: composed, its scanner refusing the checkpoint until Clear halt.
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
			t.Fatal("the halted network schedules no live scanner, so Clear halt could not resume it")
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

}

// A network's own node client is checked alone: missing it leaves out that network only.
func TestCanonicalNetworksLeaveOutOnlyTheNetworkThatCannotCompose(t *testing.T) {
	t.Parallel()
	node, err := eth_client.NewRestrictedEthereumClient("http://127.0.0.1:1", 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.Close)
	chain := &evmChain{
		cfg:          evmConfig{Mode: config.ModeTestnet},
		registry:     registry.NewRegistry(),
		canonicalRPC: map[int64]*eth_client.EthereumClient{evmSepoliaChainID: node, isolatedHealthyChainID: node},
	}
	sepolia, healthy := chainids.GetEthereumBlockchainID(models.EthereumTestnetSepolia), uuid.New()
	for chainID, blockchainID := range map[int64]uuid.UUID{
		evmSepoliaChainID: sepolia, 97: chainids.GetBSCBlockchainID(models.BSCTestnet),
		isolatedHealthyChainID: healthy,
	} {
		if err := chain.registry.RegisterEVMManager(chainID, evm_wallet.NewWalletManager(
			wallet.NewBIP44KeyGenerator(evmTestMnemonic, ""), nil, blockchainID, 60,
		)); err != nil {
			t.Fatal(err)
		}
	}

	networks, err := chain.canonicalNetworks()
	if err != nil {
		t.Fatalf("canonicalNetworks = %v, want the composable network kept", err)
	}
	kept := map[uuid.UUID]bool{}
	for _, network := range networks {
		kept[network.BlockchainID] = true
	}
	if len(networks) != 2 || !kept[sepolia] || !kept[healthy] {
		t.Fatalf("networks = %+v, want Sepolia and the network with its own node", networks)
	}
	if failures := chain.NetworkFailures(); len(failures) != 1 ||
		!strings.Contains(failures[0].Error(), "network eip155:97:") ||
		!strings.Contains(failures[0].Error(), "no raw node client") {
		t.Fatalf("failures = %v, want eip155:97 alone, for its missing node client", failures)
	}
}

type isolatedEVMNetworks struct {
	db               *gorm.DB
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
	networks.healthy = addEVMNetwork(t, isolatedHealthyChainID,
		evmCompositionNodeAt(t, isolatedHealthyChainID, networks.healthyHead), addedFeeLimits)
	// Carries secrets like a keyed provider URL: no recorded failure may repeat them.
	networks.failing = addEVMNetwork(t, isolatedFailingChainID,
		switchableEVMNode(t, evmCompositionNodeAt(t, isolatedFailingChainID, failingHead),
			networks.failingDown)+"/rpc-path-secret?key=query-secret", addedFeeLimits)
	return networks
}

// A fresh evmChain over the same database is a restart.
func (n *isolatedEVMNetworks) boot(t *testing.T, overrides map[string]string) *evmChain {
	t.Helper()
	environment := map[string]string{"EVM_OUTBOUND_ENABLED": "true"}
	maps.Copy(environment, overrides)
	return loadEVMChain(t, n.db, "", environment, config.ModeTestnet)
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
	}
	scheduled := chain.Tasks()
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
	t.Parallel()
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
