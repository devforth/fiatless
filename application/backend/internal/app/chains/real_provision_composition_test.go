package chains

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/sethvargo/go-envconfig"
	"gorm.io/gorm"
)

// Without a mnemonic Init returns "not enabled" and nothing under test runs.
var solanaCompositionMnemonic = testutil.PrivateMnemonic

// Real devnet genesis: Provision refuses a node whose genesis does not match the runtime's reference.
const solanaDevnetGenesis = "EtWTRABZaYq6iMfeYKouRu166VU2xqa1wcaWoxPkrZBG"

// Must stay real: an invented hash is refused as malformed, which proves nothing.
const solanaMainnetGenesis = "5eykt4UsFv8P8NJdTREpY1vzqKqZKvdp7ozWED5nS4qk"

func solanaCompositionNode(t *testing.T) string {
	t.Helper()
	return solanaCompositionNodeServing(t, solanaDevnetGenesis)
}

func solanaCompositionNodeServing(t *testing.T, genesis string) string {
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
			result = genesis
		case "getLatestBlockhash":
			result = map[string]any{"context": map[string]any{"slot": head},
				"value": map[string]any{"blockhash": blockhash, "lastValidBlockHeight": head + 150}}
		case "getFirstAvailableBlock":
			result = 0
		case "getBalance":
			result = map[string]any{"context": map[string]any{"slot": head}, "value": 0}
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

func provisionSolanaChain(
	t *testing.T, db *gorm.DB, nodeURL string, overrides map[string]string,
) (*solanaChain, error) {
	t.Helper()
	chain := loadSolanaChain(t, db, nodeURL, overrides, config.ModeTestnet)
	return chain, chain.Provision(context.Background())
}

// Stops before Provision, so a caller can stage rows, such as a reviewed custody binding, in between.
func loadSolanaChain(
	t *testing.T, db *gorm.DB, nodeURL string, overrides map[string]string, mode config.Mode,
) *solanaChain {
	t.Helper()
	environment := map[string]string{
		"SOLANA_WALLET_MNEMONIC": solanaCompositionMnemonic,
		"SOLANA_NODE_URL":        nodeURL,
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
		Context: context.Background(), Mode: mode,
		DB: db, Repos: repositories.NewRepositories(db),
	})
	if err != nil || !enabled {
		t.Fatalf("initialize the Solana chain: enabled=%v err=%v", enabled, err)
	}
	return chain
}

// The cutover's composition on Solana: the payout lane's sweep instance and the planner, every loop clean with nothing
// to sweep, and Sweep now a pass of that planner.
func TestSolanaSweepsComposeOnThePayoutLaneThroughRealStartup(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	chain, err := provisionSolanaChain(t, db, solanaCompositionNode(t), nil)
	if err != nil {
		t.Fatalf("provision testnet Solana with sweeping on: %v", err)
	}
	if err := chain.ValidateTasks(chain.Tasks()); err != nil {
		t.Fatalf("the composed schedule failed its own coverage check: %v", err)
	}
	ran := 0
	for _, task := range chain.Tasks() {
		if strings.Contains(task.Name, "-sweep-") {
			ran++
			if err := task.Do(context.Background()); err != nil {
				t.Errorf("%s failed with nothing to sweep: %v", task.Name, err)
			}
		}
	}
	opener, ok := chain.SweepSessionOpeners()[chain.bundle.NetworkID()].(plannerSweepOpener)
	if ran != 4 || !ok || opener.Planner != chain.sweepPlanner {
		t.Fatalf("ran %d sweep loops and Sweep now is %T, want the instance's three, the planner and its pass", ran,
			chain.SweepSessionOpeners()[chain.bundle.NetworkID()])
	}
}

func TestSolanaProvisionComposesItsLanesThroughRealStartup(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	chain, err := provisionSolanaChain(t, db, solanaCompositionNode(t), nil)
	if err != nil {
		t.Fatalf("provision testnet Solana: %v", err)
	}
	if chain.bundle == nil || !chain.bundle.Ready() {
		t.Fatal("Provision composed no canonical Solana runtime")
	}
	if chain.bundle.HistoryTask() == nil || !chain.bundle.HasHistory() {
		t.Fatal("Provision composed no history lane; every deposit wallet would stay " +
			"at history_sync_status='pending' and never be consolidated")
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

func TestSolanaRefusesANodeOnAnotherCluster(t *testing.T) {
	t.Parallel()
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
			result = solanaMainnetGenesis
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": request.ID, "result": result,
		})
	}))
	t.Cleanup(node.Close)

	chain, err := provisionSolanaChain(t, db, node.URL, nil)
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

// Pins zero values nobody should flip by accident; update it consciously when either path lands.
func TestSolanaPublishesNoCapabilityItHasNoPathFor(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	chain, err := provisionSolanaChain(t, db, solanaCompositionNode(t), nil)
	if err != nil {
		t.Fatalf("provision testnet Solana: %v", err)
	}

	native := capabilityFor(t, chain, models.AssetStandardNative)
	if !native.DepositEnabled {
		t.Fatal("a composed Solana runtime advertises no native deposit; the " +
			"assertions below would pass on a chain that published nothing")
	}

	spl := capabilityFor(t, chain, models.AssetStandardSolanaSPL)
	if spl.DepositEnabled {
		t.Error("Solana advertised an SPL deposit. No ATA is created for a deposit " +
			"wallet, so the address is guaranteed to reject the payment. Publish this " +
			"only once activation exists.")
	}

	for _, capability := range chain.PublicAssetCapabilities() {
		if capability.Standard == models.AssetStandardSolanaToken2022 {
			t.Errorf("Solana published a Token-2022 capability (%#v). Its transfer-fee "+
				"and transfer-hook extensions change what an observed amount means, so "+
				"it must stay ABSENT rather than published false until a decoder "+
				"accounts for them.", capability)
		}
	}
}
