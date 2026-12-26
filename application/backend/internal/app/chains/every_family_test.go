package chains

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainids"
	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
	"gorm.io/gorm"
)

var (
	everySepolia = chainids.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	everyBSC     = chainids.GetBSCBlockchainID(models.BSCTestnet)
	everyTron    = chainids.GetTronBlockchainID(models.TronTestnetNile)
	everySolana  = chainids.GetSolanaBlockchainID(models.SolanaDevnet)
	everyXRPL    = chainids.GetXRPLBlockchainID(models.XRPLTestnet)
	everyBitcoin = chainids.GetBitcoinBlockchainID(models.BitcoinSignet)
)

// Every family on one database with payouts on, nothing else set but its node: both built-in EVM networks and one of
// the operator's own. Again on the same database it is a restart.
func composeEveryFamily(t *testing.T, db *gorm.DB) map[string]Chain {
	t.Helper()
	addEVMNetwork(t, addedChainID, evmCompositionNodeFor(t, addedChainID), addedFeeLimits)
	tronNode := startTronCompositionNode(t, tronruntime.NileReference)
	families := map[string]Chain{
		"evm": &evmChain{}, "tron": &tronChain{}, "solana": &solanaChain{}, "xrpl": &xrplChain{}, "bitcoin": &bitcoinChain{},
	}
	for family, chain := range families {
		if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
			Target: chain.Config(), Lookuper: envconfig.MapLookuper(map[string]string{
				"ETHEREUM_WALLET_MNEMONIC": evmTestMnemonic, "ETHEREUM_NODE_URL": evmCompositionNode(t),
				"BSC_WALLET_MNEMONIC": evmTestMnemonic, "BSC_NODE_URL": evmCompositionNodeFor(t, evmBSCTestnetChainID),
				"EVM_OUTBOUND_ENABLED": "true",
				"TRON_WALLET_MNEMONIC": tronCompositionMnemonic, "TRON_NODE_ADDRESS": tronNode,
				"TRON_SOLIDITY_NODE_ADDRESS": tronNode, "TRONSCAN_BASE_URL": emptyTronscan(t),
				"TRON_OUTBOUND_ENABLED":  "true",
				"SOLANA_WALLET_MNEMONIC": solanaCompositionMnemonic, "SOLANA_NODE_URL": solanaCompositionNode(t),
				"SOLANA_OUTBOUND_ENABLED": "true",
				"XRPL_WALLET_MNEMONIC":    xrplSweepProvisionMnemonic, "XRPL_NODE_URL": xrplSweepTestNode(t),
				"XRPL_OUTBOUND_ENABLED":   "true",
				"BITCOIN_WALLET_MNEMONIC": mainnetTestMnemonic, "BITCOIN_HISTORY_INDEX_URL": "http://127.0.0.1:1",
				"BITCOIN_NODE_URL":         newBitcoinNodeServer(t, bitcoinruntime.SignetReference).URL,
				"BITCOIN_OUTBOUND_ENABLED": "true",
			}),
		}); err != nil {
			t.Fatalf("read the %s settings: %v", family, err)
		}
		enabled, err := chain.Init(Deps{
			Context: context.Background(), Mode: config.ModeTestnet, DB: db, Repos: repositories.NewRepositories(db),
		})
		if err != nil || !enabled {
			t.Fatalf("initialize %s: enabled=%v err=%v", family, enabled, err)
		}
		if err := chain.(Provisioner).Provision(context.Background()); err != nil {
			t.Fatalf("provision %s: %v", family, err)
		}
		if reporter, ok := chain.(NetworkFailureReporter); ok && len(reporter.NetworkFailures()) != 0 {
			t.Fatalf("%s left out %v", family, reporter.NetworkFailures())
		}
	}
	return families
}

// A new network takes its built-in count; one whose count the console changed keeps it over a restart.
func TestEveryNetworkStartsAtItsCountAndKeepsAStoredOne(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	added := chainids.DeriveBlockchainID("evm-80002")
	counts := func() map[uuid.UUID]int64 {
		t.Helper()
		var rows []struct {
			BlockchainID uuid.UUID
			Count        int64
		}
		if err := db.Raw(`
			SELECT head.blockchain_id, policy.required_confirmation_count AS count
			  FROM confirmation_policy_heads AS head
			  JOIN confirmation_policies AS policy
			    ON policy.id = head.policy_id AND policy.version = head.policy_version`).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		stored := map[uuid.UUID]int64{}
		for _, row := range rows {
			stored[row.BlockchainID] = row.Count
		}
		return stored
	}
	composeEveryFamily(t, db)
	want := map[uuid.UUID]int64{
		everySepolia: 64, everyBSC: 12, added: 12, everyTron: 25, everySolana: 8, everyXRPL: 1, everyBitcoin: 6,
	}
	if got := counts(); !maps.Equal(got, want) {
		t.Fatalf("new networks confirm at %v, want %v", got, want)
	}
	for network := range want {
		want[network] += 3
		testutil.NextVersionOfThePolicy(t, db, network, want[network])
	}
	composeEveryFamily(t, db)
	if got := counts(); !maps.Equal(got, want) {
		t.Fatalf("after a restart the networks confirm at %v, want the stored %v", got, want)
	}
}

// No trigger recounts a network's totals when its identity or its treasury arrives: its first start stores both, and
// the treasury's wallet, before it runs a task, so no effect or posting is there to recount.
func TestANewNetworkStoresItsIdentityAndTreasuryBeforeAnyMoney(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	stored := func() map[uuid.UUID]bool {
		t.Helper()
		var networks []uuid.UUID
		if err := db.Raw(`
			SELECT identity.blockchain_id FROM chain_runtime_identities AS identity
			  JOIN chain_signer_bindings AS binding USING (blockchain_id)
			  JOIN wallet_meta AS root USING (blockchain_id)
			  JOIN wallets AS main ON main.meta_id = root.id AND main.derivation_index = 0
			                      AND main.address = binding.main_address
			 WHERE NOT EXISTS (SELECT 1 FROM chain_effects) AND NOT EXISTS (SELECT 1 FROM ledger_postings)`).
			Scan(&networks).Error; err != nil {
			t.Fatal(err)
		}
		held := map[uuid.UUID]bool{}
		for _, network := range networks {
			held[network] = true
		}
		return held
	}
	if early := stored(); len(early) != 0 {
		t.Fatalf("before the first start %v hold an identity and a treasury", early)
	}
	composeEveryFamily(t, db)
	want := map[uuid.UUID]bool{everySepolia: true, everyBSC: true, chainids.DeriveBlockchainID("evm-80002"): true,
		everyTron: true, everySolana: true, everyXRPL: true, everyBitcoin: true}
	if got := stored(); !maps.Equal(got, want) {
		t.Fatalf("before any task ran %v hold an identity and a treasury, want %v", got, want)
	}
}

// What each family schedules with every feature on, by name: a lane that is not here stopped being composed, and nothing
// refuses to start without it. An extra task reads or pays beside a lane that already does.
func TestEveryFamilySchedulesExactlyItsLanes(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	added := chainids.DeriveBlockchainID("evm-80002")
	on := func(network uuid.UUID, prefixes ...string) []string {
		names := make([]string, 0, len(prefixes))
		for _, prefix := range prefixes {
			names = append(names, prefix+network.String())
		}
		return names
	}
	evm := []string{
		"canonical-evm-live-", "canonical-evm-confirmation-", "canonical-evm-watchdog-",
		"canonical-evm-custody-evaluation-", "canonical-evm-retention-", "canonical-evm-treasury-custody-",
		"deposit-reconciliation-",
	}
	want := map[string][]string{
		"evm": slices.Concat(on(everySepolia, evm...), on(everyBSC, evm...), on(added, evm...), []string{
			"canonical-evm-history-backfill",
			"canonical-evm-withdrawal-broadcast", "canonical-evm-withdrawal-settlement",
			"canonical-evm-withdrawal-recovery", "canonical-evm-withdrawal-reconciliation",
			"canonical-evm-sweep-withdrawal-broadcast", "canonical-evm-sweep-withdrawal-settlement",
			"canonical-evm-sweep-withdrawal-recovery", "canonical-evm-sweep-withdrawal-reconciliation",
			"canonical-evm-sweep-planner",
		}),
		"tron": append(on(everyTron,
			"canonical-tron-live-", "canonical-tron-confirmation-", "canonical-tron-watchdog-",
			"canonical-tron-custody-evaluation-", "canonical-tron-retention-", "canonical-tron-treasury-custody-",
			"canonical-tron-history-", "tron-read-mode-", "deposit-reconciliation-",
		),
			"canonical-tron-withdrawal-broadcast", "canonical-tron-withdrawal-recovery",
			"canonical-tron-withdrawal-settlement",
			"canonical-tron-sweep-withdrawal-broadcast", "canonical-tron-sweep-withdrawal-recovery",
			"canonical-tron-sweep-withdrawal-settlement", "canonical-tron-sweep-planner",
		),
		"solana": append(on(everySolana,
			"canonical-solana-live-", "canonical-solana-confirmation-", "canonical-solana-watchdog-",
			"canonical-solana-custody-evaluation-", "canonical-solana-retention-", "canonical-solana-treasury-custody-",
			"canonical-solana-history-", "deposit-reconciliation-",
		),
			"canonical-solana-withdrawal-broadcast", "canonical-solana-withdrawal-recovery",
			"canonical-solana-withdrawal-settlement",
			"canonical-solana-sweep-withdrawal-broadcast", "canonical-solana-sweep-withdrawal-recovery",
			"canonical-solana-sweep-withdrawal-settlement", "canonical-solana-sweep-planner",
		),
		"xrpl": append(on(everyXRPL,
			"canonical-xrpl-live-", "canonical-xrpl-confirmation-", "canonical-xrpl-watchdog-",
			"canonical-xrpl-custody-evaluation-", "canonical-xrpl-retention-", "canonical-xrpl-history-",
			"deposit-reconciliation-",
		),
			"canonical-xrpl-withdrawal-broadcast", "canonical-xrpl-withdrawal-recovery",
			"canonical-xrpl-withdrawal-settlement",
			"canonical-xrpl-sweep-withdrawal-broadcast", "canonical-xrpl-sweep-withdrawal-recovery",
			"canonical-xrpl-sweep-withdrawal-settlement", "canonical-xrpl-sweep-planner",
		),
		"bitcoin": append(on(everyBitcoin,
			"canonical-bitcoin-live-", "canonical-bitcoin-confirmation-", "canonical-bitcoin-watchdog-",
			"canonical-bitcoin-custody-evaluation-", "canonical-bitcoin-retention-", "canonical-bitcoin-history-",
			"bitcoin-utxo-ingest-", "deposit-reconciliation-",
		),
			"canonical-bitcoin-withdrawal-broadcast", "canonical-bitcoin-withdrawal-settlement",
			"canonical-bitcoin-sweep-open", "canonical-bitcoin-sweep-execute",
			"canonical-bitcoin-sweep-link", "canonical-bitcoin-sweep-settlement",
		),
	}
	for family, chain := range composeEveryFamily(t, db) {
		for _, task := range chain.(TaskProvider).Tasks() {
			if task.CycleDelay == nil || *task.CycleDelay <= 0 {
				t.Errorf("%s: %q never waits between runs", family, task.Name)
				continue
			}
			// A signed Solana or XRPL transaction lands within about a minute, so its send ticks well inside it.
			if strings.HasSuffix(task.Name, "-broadcast") && (family == "solana" || family == "xrpl") &&
				*task.CycleDelay > 20*time.Second {
				t.Errorf("%q ticks every %s, past a third of its transaction's minute", task.Name, *task.CycleDelay)
			}
		}
		scheduled := taskNames(chain.(TaskProvider))
		slices.Sort(scheduled)
		slices.Sort(want[family])
		if !slices.Equal(scheduled, want[family]) {
			t.Errorf("%s schedules\n%s\nwant\n%s", family, strings.Join(scheduled, "\n"), strings.Join(want[family], "\n"))
		}
	}
}
