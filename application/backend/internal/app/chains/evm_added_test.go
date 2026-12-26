package chains

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const addedChainID int64 = 80002

var (
	evmTestMnemonic = testutil.PrivateMnemonic
	// On no public list: every network refuses a published test phrase.
	mainnetTestMnemonic = testutil.PrivateMnemonic
	addedFeeLimits      = map[string]string{"MAXIMUM_GAS_LIMIT": "1000000",
		"MAXIMUM_FEE_PER_GAS_ATOMIC": "100000000000", "MAXIMUM_TOTAL_FEE_ATOMIC": "1000000000000000"}
)

// Adds a network as an operator does: its node, and other settings by the end of their names.
func addEVMNetwork(t *testing.T, chainID int64, nodeURL string, settings map[string]string) uuid.UUID {
	t.Helper()
	prefix := fmt.Sprintf("EVM_%d_", chainID)
	t.Setenv(prefix+"NODE_URL", nodeURL)
	t.Setenv(prefix+"RPS", "1000")
	for name, value := range settings {
		t.Setenv(prefix+name, value)
	}
	return chainids.DeriveBlockchainID(fmt.Sprintf("evm-%d", chainID))
}

// Each bad line is reported by its setting; the networks beside it, built in or added, all run.
func TestAMalformedNetworkSettingLeavesOutOnlyItsOwnNetwork(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	healthy := addEVMNetwork(t, addedChainID, evmCompositionNodeFor(t, addedChainID), nil)
	for setting, value := range map[string]string{
		"EVM_base_NODE_URL": "https://base.example.com/v2/secret", "EVM__NODE_URL": "https://base.example.com/v2/secret",
		"EVM_080002_NODE_URL": "https://base.example.com/v2/secret", "EVM_-5_NODE_URL": "https://base.example.com/v2/secret",
		"EVM_1_NODE_URL": "https://eth.example.com/v2/secret", "EVM_97_NODE_URL": "https://bsc.example.com/v2/secret",
		"EVM_11155111_NODE_URL": evmCompositionNode(t),
		"EVM_137_NODE_URL":      "",
		"EVM_8453_NODE_URL":     "https://base.example.com/v2/secret", "EVM_8453_RPS": "fast",
		"EVM_10_NODE_URL": "https://op.example.com/v2/secret", "EVM_10_MAXIMUM_GAS_LIMIT": "21000",
		"EVM_100_NODE_URL": "https://gnosis.example.com/v2/secret", "EVM_100_NAME": "Gnosis\nMainnet",
		"EVM_42161_NODE_URL": "https://arb.example.com/v2/secret", "EVM_42161_EXPLORER_URL": "https://arbiscan.io/tx/secret",
		// A setting with no node line adds nothing.
		"EVM_250_NAME": "Fantom",
	} {
		t.Setenv(setting, value)
	}

	chain := loadEVMChain(t, db, evmCompositionNode(t), nil, config.ModeTestnet)
	running := chain.RuntimeBlockchainIDs()
	slices.SortFunc(running, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	want := []uuid.UUID{healthy, chainids.GetEthereumBlockchainID(models.EthereumTestnetSepolia)}
	slices.SortFunc(want, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	if !slices.Equal(running, want) {
		t.Fatalf("running networks = %v, want Sepolia and the added network %v", running, want)
	}
	failures := chain.NetworkFailures()
	for _, want := range []string{
		"EVM_base_NODE_URL names no network", "EVM__NODE_URL names no network", "EVM_080002_NODE_URL names no network",
		"EVM_-5_NODE_URL names no network",
		"EVM_1_NODE_URL: chain 1 is built in; set ETHEREUM_NODE_URL instead",
		"EVM_97_NODE_URL: chain 97 is built in; set BSC_NODE_URL instead",
		"EVM_11155111_NODE_URL: chain 11155111 is built in; set ETHEREUM_NODE_URL instead",
		"network eip155:137: EVM_137_NODE_URL: ",
		"network eip155:8453: EVM_8453_RPS must be a number above 0",
		"network eip155:10: EVM_10_MAXIMUM_*: ",
		"network eip155:100: EVM_100_NAME takes up to 200 printable characters",
		"network eip155:42161: EVM_42161_EXPLORER_URL must be an https:// URL",
	} {
		index := slices.IndexFunc(failures, func(err error) bool { return strings.HasPrefix(err.Error(), want) })
		if index < 0 {
			t.Fatalf("nothing reported starts with %q among %q", want, failures)
		}
		if text := failures[index].Error(); !strings.Contains(text, "recreate the api with the new environment") ||
			strings.Contains(text, "secret") {
			t.Fatalf("%q names no next step, or a node URL", text)
		}
		failures = slices.Delete(failures, index, index+1)
	}
	if len(failures) != 0 {
		t.Fatalf("also left out: %q", failures)
	}
	var added int64
	if err := db.Raw(`SELECT count(*) FROM chains WHERE code LIKE 'evm-%'`).Scan(&added).Error; err != nil || added != 1 {
		t.Fatalf("%d added networks have rows (%v), want the running one alone", added, err)
	}
}

// Without its line a network does not run and its rows stay; with it again the same network, treasury and deposit
// addresses go on.
func TestANetworkTakenOutAndPutBackKeepsItsIdentityAndAddresses(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	addEVMNetwork(t, addedChainID+1, evmCompositionNodeFor(t, addedChainID+1), nil)
	network := addEVMNetwork(t, addedChainID, evmCompositionNodeFor(t, addedChainID),
		map[string]string{"NAME": "Polygon Amoy", "SYMBOL": "POL"})
	start := func() *evmChain {
		t.Helper()
		chain, err := provisionEVMChain(t, db, "", nil)
		if err != nil || len(chain.NetworkFailures()) != 0 {
			t.Fatalf("start: %v, left out %v", err, chain.NetworkFailures())
		}
		t.Cleanup(func() { _ = chain.Close() })
		return chain
	}
	addresses := func() []string {
		t.Helper()
		var held []string
		if err := db.Raw(`
			SELECT network.name || ' ' || network.symbol || ' ' || wallet.derivation_index || ' ' || wallet.address
			  FROM wallets AS wallet JOIN wallet_meta AS meta ON meta.id = wallet.meta_id
			  JOIN blockchains AS network ON network.id = meta.blockchain_id
			 WHERE network.id = ? ORDER BY wallet.derivation_index`, network).Scan(&held).Error; err != nil {
			t.Fatal(err)
		}
		return held
	}
	issue := func(chain *evmChain) {
		t.Helper()
		sources, err := chain.DepositAddressSources()
		if err == nil {
			err = db.Transaction(func(tx *gorm.DB) error {
				_, err := sources[network].Create(context.Background(), tx, uuid.New())
				return err
			})
		}
		if err != nil {
			t.Fatalf("create a deposit address: %v", err)
		}
	}

	issue(start())
	first := addresses()
	if len(first) != 2 || first[0] != "Polygon Amoy POL 0 "+evmTestTreasury.Hex() {
		t.Fatalf("after the first start the network holds %q, want its treasury and one deposit address", first)
	}

	line := os.Getenv("EVM_80002_NODE_URL")
	if err := os.Unsetenv("EVM_80002_NODE_URL"); err != nil {
		t.Fatal(err)
	}
	if running := start().RuntimeBlockchainIDs(); len(running) != 1 || running[0] == network {
		t.Fatalf("without its line the running networks are %v, want the other alone", running)
	}
	if held := addresses(); !slices.Equal(held, first) {
		t.Fatalf("without its line the network holds %q, want its rows kept: %q", held, first)
	}

	t.Setenv("EVM_80002_NODE_URL", line)
	again := start()
	if !slices.Contains(again.RuntimeBlockchainIDs(), network) {
		t.Fatalf("with its line again %s is not among %v", network, again.RuntimeBlockchainIDs())
	}
	issue(again)
	if held := addresses(); len(held) != 3 || !slices.Equal(held[:2], first) || strings.Contains(held[2], first[1]) {
		t.Fatalf("with its line again the network holds %q, want %q and the next address", held, first)
	}
}

// A later start, as the runtime role, writes the name, symbol and explorer its settings give and nothing else; without
// a name and a symbol the stored ones stay, and without an explorer there is no link.
func TestALaterStartFollowsTheNameSymbolAndExplorerOfItsSettings(t *testing.T) {
	owner := testutil.NewPostgresDB(t)
	db := runtimeRoleDB(t, owner)
	network := addEVMNetwork(t, addedChainID, evmCompositionNodeFor(t, addedChainID), addedFeeLimits)
	// What the API answers, and the three rows a start writes them on.
	shown := func() string {
		t.Helper()
		chain, err := provisionEVMChain(t, db, "", nil)
		if err != nil || len(chain.NetworkFailures()) != 0 {
			t.Fatalf("start: %v, left out %v", err, chain.NetworkFailures())
		}
		t.Cleanup(func() { _ = chain.Close() })
		store := publicAPIStore(t, db, []Chain{chain})
		networks, err := store.ListNetworks(t.Context(), repositories.NetworkListQuery{Limit: 10})
		if err != nil || len(networks) != 1 {
			t.Fatalf("networks = %+v, %v", networks, err)
		}
		assets, err := store.ListAssets(t.Context(), repositories.AssetListQuery{Limit: 10})
		if err != nil || len(assets) != 1 {
			t.Fatalf("assets = %+v, %v", assets, err)
		}
		link := "no link"
		if networks[0].ExplorerURL != nil {
			link = *networks[0].ExplorerURL
		}
		var rows string
		if err := db.Raw(`
			SELECT concat_ws(' ', network.name, network.symbol, chain.name, chain.symbol, coin.name, coin.symbol)
			  FROM blockchains AS network JOIN chains AS chain ON chain.id = network.chain_id
			  JOIN coins AS coin ON coin.id = chain.native_coin_id WHERE network.id = ?`, network).
			Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%s %s, %s %s, %s; %s", networks[0].Name, networks[0].NativeSymbol, assets[0].Name,
			assets[0].Symbol, link, rows)
	}
	require := func(when, name, symbol, link string) {
		t.Helper()
		label := name + " " + symbol
		if got, want := shown(), fmt.Sprintf("%s, %s, %s; %s %s %s", label, label, link, label, label, label); got != want {
			t.Fatalf("%s the network is shown as %q, want %q", when, got, want)
		}
	}
	read := func(query string) (rows []string) {
		t.Helper()
		if err := owner.Raw(query, map[string]any{"network": network}).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		return rows
	}
	// Every other column of its rows, its keys, assets, addresses and policies.
	identity := func() (rows []string) {
		t.Helper()
		const family = "(SELECT chain_id FROM blockchains WHERE id = @network)"
		for table, where := range map[string]string{
			"blockchains": "id = @network", "chains": "id = " + family,
			"coins":                    "id = (SELECT native_coin_id FROM chains WHERE id = " + family + ")",
			"chain_assets":             "blockchain_id = @network",
			"chain_signer_bindings":    "blockchain_id = @network",
			"confirmation_policies":    "blockchain_id = @network",
			"evm_fee_policies":         "blockchain_id = @network",
			"chain_sweep_policies":     "chain_asset_id IN (SELECT id FROM chain_assets WHERE blockchain_id = @network)",
			"wallets":                  "meta_id IN (SELECT id FROM wallet_meta WHERE blockchain_id = @network)",
			"wallet_meta":              "blockchain_id = @network",
			"chain_runtime_identities": "blockchain_id = @network",
		} {
			held := read(`SELECT '` + table + ` ' || (to_jsonb(held) - ARRAY['name', 'symbol', 'explorer_url', 'updated_at'])::text
				FROM ` + table + ` AS held WHERE ` + where)
			if len(held) == 0 {
				t.Fatalf("the network holds no row of %s, so nothing shows that it stays", table)
			}
			rows = append(rows, held...)
		}
		slices.Sort(rows)
		return rows
	}
	versions := func() []string {
		t.Helper()
		return read(`SELECT network.xmin || ' ' || chain.xmin || ' ' || coin.xmin
			FROM blockchains AS network JOIN chains AS chain ON chain.id = network.chain_id
			JOIN coins AS coin ON coin.id = chain.native_coin_id WHERE network.id = @network`)
	}

	require("without settings", "EVM-80002", "EVM-80002", "no link")
	enterEVMNativeSweepPolicy(t, owner, network)
	first := identity()

	const explorer = "https://amoy.polygonscan.com/tx/{{tx_id}}"
	t.Setenv("EVM_80002_NAME", "Polygon Amoy")
	t.Setenv("EVM_80002_SYMBOL", "POL")
	t.Setenv("EVM_80002_EXPLORER_URL", explorer)
	require("with settings", "Polygon Amoy", "POL", explorer)
	written := versions()
	require("with the same settings", "Polygon Amoy", "POL", explorer)
	if again := versions(); !slices.Equal(again, written) {
		t.Fatalf("a start with the same settings wrote the rows again: %q, then %q", written, again)
	}

	for _, setting := range []string{"NAME", "SYMBOL", "EXPLORER_URL"} {
		if err := os.Unsetenv("EVM_80002_" + setting); err != nil {
			t.Fatal(err)
		}
	}
	require("with the settings gone", "Polygon Amoy", "POL", "no link")
	if last := identity(); !slices.Equal(last, first) {
		t.Fatalf("the network's identity, keys, assets, addresses and policies became\n%s\nfrom\n%s",
			strings.Join(last, "\n"), strings.Join(first, "\n"))
	}
}

// Only what the console makes a link of is an explorer; the refusal names the setting, never the value.
func TestAnExplorerIsAnHTTPSPageWithOnePlaceForTheHash(t *testing.T) {
	for value, taken := range map[string]bool{
		"": true,
		"https://sepolia.basescan.org/tx/{{tx_id}}":    true,
		"https://scan.example/#/tx/{{tx_id}}?net=base": true,
		"https://scan.example":                         false,
		"https://scan.example/tx/{tx_hash}":            false,
		"https://scan.example/{{tx_id}}/tx/{{tx_id}}":  false,
		"http://scan.example/tx/{{tx_id}}":             false,
		"http://127.0.0.1/tx/{{tx_id}}":                false,
		"javascript:alert('{{tx_id}}')":                false,
		"https:///tx/{{tx_id}}":                        false,
		"https://user:pass@scan.example/tx/{{tx_id}}":  false,
		"https://scan.example/\u202ext/{{tx_id}}":      false,
		"scan.example/tx/{{tx_id}}":                    false,
	} {
		t.Setenv("EVM_80002_EXPLORER_URL", value)
		spec := (&evmChain{}).addedSpec(addedChainID, "EVM_80002_NODE_URL")
		if taken && (spec.err != nil || spec.explorerURL != value) {
			t.Errorf("%q = %q, %v; want it taken as written", value, spec.explorerURL, spec.err)
		}
		if !taken && (spec.err == nil || !strings.HasPrefix(spec.err.Error(), "EVM_80002_EXPLORER_URL must be") ||
			strings.Contains(spec.err.Error(), "scan.example")) {
			t.Errorf("%q: %v; want a refusal that names the setting alone", value, spec.err)
		}
	}
}

// The seed is Ethereum's: a published phrase is refused naming its setting in both modes, and a missing one too.
func TestAnAddedNetworkNeedsAPrivateSeed(t *testing.T) {
	for _, mode := range []config.Mode{config.ModeMainnet, config.ModeTestnet} {
		for mnemonic, want := range map[string]string{
			"abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about": "network " +
				"eip155:80002: ETHEREUM_WALLET_MNEMONIC is a public test phrase; generate a fresh seed offline and recreate " +
				"the api with the new environment",
			"": "network eip155:80002: EVM_80002_NODE_URL needs ETHEREUM_WALLET_MNEMONIC, the seed of every network added " +
				"by its chain id; set it and recreate the api with the new environment",
		} {
			addEVMNetwork(t, addedChainID, "https://rpc.example.com/v2/secret", nil)
			chain := &evmChain{cfg: evmConfig{EthereumMnemonic: mnemonic}}
			enabled, err := chain.Init(Deps{Context: context.Background(), Mode: mode})
			if failures := chain.NetworkFailures(); err != nil || enabled || len(failures) != 1 || failures[0].Error() != want {
				t.Fatalf("%s: enabled=%v err=%v failures=%q, want %q", mode, enabled, err, failures, want)
			}
		}
	}
}

// Ethereum's seed alone does not ask for Ethereum once it serves an added network; with no added network it still does.
func TestEthereumStaysOffWhenItsSeedServesOnlyAddedNetworks(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	added := addEVMNetwork(t, addedChainID, evmCompositionNodeFor(t, addedChainID), nil)
	chain := loadEVMChain(t, db, "", nil, config.ModeTestnet)
	if running := chain.RuntimeBlockchainIDs(); !slices.Equal(running, []uuid.UUID{added}) || len(chain.NetworkFailures()) != 0 {
		t.Fatalf("running %v, left out %v; want the added network alone", running, chain.NetworkFailures())
	}

	if err := os.Unsetenv("EVM_80002_NODE_URL"); err != nil {
		t.Fatal(err)
	}
	alone := &evmChain{cfg: evmConfig{EthereumMnemonic: evmTestMnemonic}}
	if _, err := alone.Init(Deps{Context: context.Background(), Mode: config.ModeTestnet, DB: db}); err != nil ||
		len(alone.NetworkFailures()) != 1 || !strings.Contains(alone.NetworkFailures()[0].Error(), "ETHEREUM_NODE_URL") {
		t.Fatalf("Ethereum with a seed and no node: %v, left out %v; want ETHEREUM_NODE_URL named", err,
			alone.NetworkFailures())
	}
}

// The network's environment is what the API tells a testnet by, and its rows say what its settings did.
func TestAnAddedNetworksRowsCarryItsSettings(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	network := addEVMNetwork(t, addedChainID, evmCompositionNodeFor(t, addedChainID), nil)
	loadEVMChain(t, db, "", nil, config.ModeTestnet)
	var row struct {
		Code, Name, Symbol, Network, Meta string
		Active                            bool
	}
	if err := db.Raw(`
		SELECT chain.code, network.name, network.symbol, network.network, network.meta::text AS meta, chain.is_active AS active
		  FROM blockchains AS network JOIN chains AS chain ON chain.id = network.chain_id WHERE network.id = ?`, network).
		Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	var meta map[string]string
	if err := json.Unmarshal([]byte(row.Meta), &meta); err != nil {
		t.Fatalf("metadata %q: %v", row.Meta, err)
	}
	if row.Code != "evm-80002" || row.Name != "EVM-80002" || row.Symbol != "EVM-80002" || row.Network != "EVM" ||
		!row.Active || len(meta) != 1 || meta["environment"] != "testnet" {
		t.Fatalf("the network's rows = %+v", row)
	}
}
