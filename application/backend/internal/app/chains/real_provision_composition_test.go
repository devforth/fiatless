package chains

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	"fiatless/internal/config"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/sethvargo/go-envconfig"
	"gorm.io/gorm"
)

// The fixtures in this file build a chain the way startup does — environment
// through envconfig, Init, then Provision against a real database and a real
// HTTP node — for the families that had no such fixture. R0 requires it: a test
// that assigns a worker into a chain struct proves the type compiles, not that
// any deployment ever composes one, and every failure it would catch is silent.

// solanaCompositionMnemonic is a throwaway BIP-39 phrase. It never holds funds;
// it exists because Init returns "not enabled" without one, so a fixture without
// a mnemonic would pass by never running the code it claims to test.
const solanaCompositionMnemonic = "test test test test test test test test test test test junk"

// solanaDevnetGenesis is devnet's real genesis hash. Provision refuses a node
// whose genesis does not start with the reference this runtime serves, so the
// stub must answer with the true value rather than an invented one — that
// refusal is the only thing standing between a mainnet-configured deployment
// pointed at devnet and an immutable mainnet identity over devnet data.
const solanaDevnetGenesis = "EtWTRABZaYq6iMfeYKouRu166VU2xqa1wcaWoxPkrZBG"

// solanaMainnetGenesis is mainnet-beta's real genesis hash, and it must stay
// real: an invented value that happens to be 31 bytes is refused as a malformed
// hash, which passes an "it was refused" assertion while proving nothing about
// whether the cluster is checked at all.
const solanaMainnetGenesis = "5eykt4UsFv8P8NJdTREpY1vzqKqZKvdp7ozWED5nS4qk"

// solanaCompositionNode answers every read a Solana start-up makes: the genesis
// identity probe, and the slot/block reads its checkpoint anchors on.
func solanaCompositionNode(t *testing.T) string {
	t.Helper()
	const head = uint64(100)
	blockhash := "9zt5Vw2rQ3PQ7DoTJFxMv4wcDdvfxpWt3Z9dyBnZ3XPd"
	parenthash := "3sPCM8mM9xz1hXo1MHwHaRi9mrgD3Yr5LmHrpFwEDKfw"
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string `json:"method"`
			ID     any    `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		var result any
		switch request.Method {
		case "getGenesisHash":
			result = solanaDevnetGenesis
		case "getSlot":
			result = head
		case "getFirstAvailableBlock":
			result = 0
		case "getBlocks":
			result = []uint64{head}
		case "getBlock", "getBlockWithOpts":
			result = map[string]any{
				"blockhash": blockhash, "previousBlockhash": parenthash,
				"parentSlot": head - 1, "blockHeight": head, "blockTime": 1700000000,
				"transactions": []any{},
			}
		default:
			result = []any{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": request.ID, "result": result,
		})
	}))
	t.Cleanup(node.Close)
	return node.URL
}

// provisionSolanaChain runs the real startup sequence and returns whatever
// Provision returned, so a caller can assert either half.
func provisionSolanaChain(
	t *testing.T, db *gorm.DB, nodeURL string, overrides map[string]string,
) (*solanaChain, error) {
	t.Helper()
	environment := map[string]string{
		"SOLANA_WALLET_MNEMONIC":        solanaCompositionMnemonic,
		"SOLANA_NODE_URL":               nodeURL,
		"SOLANA_CANONICAL_ENABLED":      "true",
		"SOLANA_CHECKPOINT_MAXIMUM_AGE": "1h",
	}
	for name, value := range overrides {
		environment[name] = value
	}
	chain := &solanaChain{}
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: chain.Config(), Lookuper: envconfig.MapLookuper(environment),
	}); err != nil {
		t.Fatalf("process Solana configuration: %v", err)
	}
	enabled, err := chain.Init(Deps{
		Context: context.Background(), Mode: config.ModeTestnet,
		DB: db, Repos: repositories.NewRepositories(db),
	})
	if err != nil || !enabled {
		t.Fatalf("initialize the Solana chain: enabled=%v err=%v", enabled, err)
	}
	return chain, chain.Provision(context.Background())
}

// TestSolanaProvisionComposesItsLanesThroughRealStartup is R0's positive
// composition case for Solana: env → Init → Provision, nothing injected.
func TestSolanaProvisionComposesItsLanesThroughRealStartup(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	chain, err := provisionSolanaChain(t, db, solanaCompositionNode(t), nil)
	if err != nil {
		t.Fatalf("provision testnet Solana: %v", err)
	}
	if chain.bundle == nil || !chain.bundle.Ready() {
		t.Fatal("Provision composed no canonical Solana runtime")
	}
	if chain.historyWorker == nil || chain.historyHook == nil {
		t.Fatal("Provision composed no history lane; every deposit wallet would stay " +
			"at history_sync_status='pending' and never be consolidated")
	}
	if chain.ActivationHook() == nil {
		t.Fatal("the chain contributes no activation hook, so wallet allocation " +
			"enqueues no history job and the boundary H is never frozen")
	}
	requireTask(t, taskNames(chain), "canonical-solana-history-")
	if err := chain.ValidateTasks(chain.Tasks()); err != nil {
		t.Fatalf("the composed schedule failed its own coverage check: %v", err)
	}
	if reference := chain.canonicalReference(); !strings.HasPrefix(solanaDevnetGenesis, reference) {
		t.Fatalf("the fixture node serves genesis %s, which is not the %s cluster this runtime provisions",
			solanaDevnetGenesis, reference)
	}
}

// TestSolanaRefusesANodeOnAnotherCluster is the negative half. The CAIP-2
// identity row is immutable once written, so a node on the wrong cluster must be
// refused BEFORE provisioning writes it.
func TestSolanaRefusesANodeOnAnotherCluster(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string `json:"method"`
			ID     any    `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		result := any([]any{})
		if request.Method == "getGenesisHash" {
			// Mainnet-beta's genesis, served to a devnet-configured runtime.
			result = solanaMainnetGenesis
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": request.ID, "result": result,
		})
	}))
	t.Cleanup(node.Close)

	chain, err := provisionSolanaChain(t, db, node.URL, nil)
	// Which refusal, not merely that one happened: a fixture that fails for an
	// unrelated reason — an unreachable node, a missing seed — passes a bare
	// "err != nil" while proving nothing about the identity check.
	if !errors.Is(err, solanaruntime.ErrNetworkMismatch) {
		t.Fatalf("provisioning against another cluster's node = %v, want %v",
			err, solanaruntime.ErrNetworkMismatch)
	}
	if chain.bundle != nil {
		t.Fatal("the refused runtime was still retained on the chain")
	}
	var identities int64
	if err := db.Raw(`SELECT count(*) FROM chain_runtime_identities`).
		Scan(&identities).Error; err != nil {
		t.Fatalf("count provisioned identities: %v", err)
	}
	if identities != 0 {
		t.Fatalf("the refused runtime wrote %d immutable identity rows", identities)
	}
}
