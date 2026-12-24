package chains

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	eth_client "github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/client"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/registry"
	"github.com/devforth/fiatless/application/backend/internal/wallet"
	evm_wallet "github.com/devforth/fiatless/application/backend/internal/wallets/evm"

	"github.com/google/uuid"
)

// Sepolia, BSC testnet and an added network.
func TestEachEVMNetworkCarriesItsOwnScannerSchedule(t *testing.T) {
	t.Parallel()
	chain := &evmChain{}
	chain.cfg.Mode = config.ModeTestnet
	node, err := eth_client.NewRestrictedEthereumClient("http://127.0.0.1:1", 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.Close)
	chain.registry = registry.NewRegistry()
	chain.canonicalRPC = map[int64]*eth_client.EthereumClient{evmSepoliaChainID: node, 97: node, addedChainID: node}
	for chainID, blockchainID := range map[int64]uuid.UUID{
		evmSepoliaChainID: chainids.GetEthereumBlockchainID(models.EthereumTestnetSepolia),
		97:                chainids.GetBSCBlockchainID(models.BSCTestnet), addedChainID: uuid.New(),
	} {
		if err := chain.registry.RegisterEVMManager(chainID, evm_wallet.NewWalletManager(
			wallet.NewBIP44KeyGenerator(evmTestMnemonic, ""), nil, blockchainID, 60,
		)); err != nil {
			t.Fatal(err)
		}
	}

	networks, err := chain.canonicalNetworks()
	if err != nil {
		t.Fatal(err)
	}
	if len(networks) != 3 {
		t.Fatalf("%d networks compose, want 3", len(networks))
	}
	for _, network := range networks {
		if !network.RequireTraces {
			t.Fatalf("testnet network eip155:%d does not require traces", network.ChainID)
		}
		// Only BSC's scanner polls faster than the schedule's 10 s.
		if want := map[int64]time.Duration{97: 3 * time.Second}[network.ChainID]; network.ScannerPollInterval != want {
			t.Fatalf("network eip155:%d polls its scanner every %s, want %s", network.ChainID,
				network.ScannerPollInterval, want)
		}
		// Only BSC names the per-call latency checklist section 1 asks of its node.
		if want := map[int64]time.Duration{97: 700 * time.Millisecond}[network.ChainID]; network.NodeCallBound != want {
			t.Fatalf("network eip155:%d names a node call bound of %s, want %s", network.ChainID,
				network.NodeCallBound, want)
		}
	}
}

func TestAMainnetEVMNetworkRequiresTraces(t *testing.T) {
	t.Parallel()
	node, err := eth_client.NewRestrictedEthereumClient("http://127.0.0.1:1", 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.Close)
	chain := &evmChain{
		cfg:          evmConfig{Mode: config.ModeMainnet},
		registry:     registry.NewRegistry(),
		canonicalRPC: map[int64]*eth_client.EthereumClient{56: node},
	}
	if err := chain.registry.RegisterEVMManager(56, evm_wallet.NewWalletManager(
		wallet.NewBIP44KeyGenerator(evmTestMnemonic, ""), nil, chainids.GetBSCBlockchainID(models.BSCMainnet), 60,
	)); err != nil {
		t.Fatal(err)
	}
	networks, err := chain.canonicalNetworks()
	if err != nil {
		t.Fatal(err)
	}
	if len(networks) != 1 || !networks[0].RequireTraces || networks[0].ScannerPollInterval != 3*time.Second ||
		networks[0].NodeCallBound != 700*time.Millisecond {
		t.Fatalf("mainnet networks = %+v, want BSC requiring traces, polling its scanner every 3 s and naming 700ms "+
			"a call", networks)
	}
}

// Refuses both trace methods the way geth refuses a method it lacks; everything else goes upstream.
func traceRefusingEVMNode(t *testing.T, upstream string) string {
	t.Helper()
	target, err := url.Parse(upstream)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var request struct {
			Method string          `json:"method"`
			ID     json.RawMessage `json:"id"`
		}
		if json.Unmarshal(body, &request) == nil &&
			(request.Method == "debug_traceBlockByNumber" || request.Method == "trace_block") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "error": map[string]any{
				"code": -32601, "message": "the method " + request.Method + " does not exist/is not available",
			}})
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(node.Close)
	return node.URL
}

func TestATestnetNodeWithoutTracesComposesAndIsNamedAsAGap(t *testing.T) {
	networks := newIsolatedEVMNetworks(t)
	healthyRPC := fmt.Sprintf("EVM_%d_NODE_URL", isolatedHealthyChainID)
	t.Setenv(healthyRPC, traceRefusingEVMNode(t, os.Getenv(healthyRPC)))
	chain := networks.boot(t, nil)
	if err := chain.Provision(context.Background()); err != nil {
		t.Fatalf("a testnet node without traces stopped provisioning: %v", err)
	}
	gaps := chain.CoverageGaps()
	if len(gaps) != 1 || !strings.Contains(gaps[0], fmt.Sprintf("eip155:%d", isolatedHealthyChainID)) ||
		!strings.Contains(gaps[0], "commits no block with transactions: pick a node plan that has it") {
		t.Fatalf("coverage gaps = %q, want the traceless network named in one plain line", gaps)
	}
	// The node's own refusal never reaches /readyz: the line names what the plan lacks.
	if strings.Contains(gaps[0], "does not exist") || strings.Contains(gaps[0], "-32601") {
		t.Fatalf("coverage gap %q quotes the node's raw answer", gaps[0])
	}
}
