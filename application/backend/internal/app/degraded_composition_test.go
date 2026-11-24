package app

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fiatless/internal/app/chains"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/tasks"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	healthyEVMChainID       int64 = 80002
	misconfiguredEVMChainID int64 = 80003
	sepoliaChainID          int64 = 11155111
	evmChainName                  = "EVM (Ethereum/BSC)"
)

func evmNetworkID(chainID int64) uuid.UUID {
	if chainID == sepoliaChainID {
		return constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	}
	return constants.DeriveBlockchainID(fmt.Sprintf("evm-%d", chainID))
}

// Through app.New as the runtime role: one network's own misconfiguration leaves out that network alone.
func TestOneMisconfiguredEVMNetworkLeavesOnlyItselfOut(t *testing.T) {
	for _, test := range []struct {
		name         string
		misconfigure func(t *testing.T, admin *gorm.DB)
		leftOut      int64
		composed     []int64
		reason       string
	}{
		{
			name: "its metadata does not decode",
			misconfigure: func(t *testing.T, admin *gorm.DB) {
				execAdmin(t, admin, `UPDATE blockchains SET meta = ? WHERE id = ?`,
					`{"schema_version":1,"chain_id":80003,"rpc_url":"https://node.invalid/key"}`,
					evmNetworkID(misconfiguredEVMChainID))
			},
			leftOut: misconfiguredEVMChainID, composed: []int64{healthyEVMChainID},
			reason: "decode dynamic EVM metadata v1",
		},
		{
			name: "its indexer key env is unset",
			misconfigure: func(t *testing.T, _ *gorm.DB) {
				t.Setenv(fmt.Sprintf("APP_INDEXER_KEY_%d", misconfiguredEVMChainID), "")
			},
			leftOut: misconfiguredEVMChainID, composed: []int64{healthyEVMChainID},
			reason: "API-key reference is unresolved",
		},
		{
			name: "its signer binding names another custody identity",
			misconfigure: func(t *testing.T, admin *gorm.DB) {
				now := time.Now().UTC()
				if err := admin.Create(&models.ChainSignerBinding{
					BlockchainID: evmNetworkID(misconfiguredEVMChainID), SignerProfile: "app-signer",
					DerivationScheme: "bip44", CoinType: 60,
					MainAddress:        "0x1111111111111111111111111111111111111111",
					MainDerivationPath: "m/44'/60'/0'/0/0",
					ActivatedAt:        now, CreatedBy: "test", ChangeReason: "another custody identity",
					CreatedAt: now,
				}).Error; err != nil {
					t.Fatalf("stage the other custody identity: %v", err)
				}
			},
			leftOut: misconfiguredEVMChainID, composed: []int64{healthyEVMChainID},
			reason: "signer binding differs from configured custody identity",
		},
		{
			name: "its native token disagrees on decimals",
			misconfigure: func(t *testing.T, admin *gorm.DB) {
				execAdmin(t, admin, `UPDATE tokens SET decimals = 6 WHERE blockchain_id = ? AND type = ?`,
					evmNetworkID(misconfiguredEVMChainID), models.TokenTypeNative)
			},
			leftOut: misconfiguredEVMChainID, composed: []int64{healthyEVMChainID},
			reason: "native decimals disagree: metadata=18 legacy_token=6",
		},
		{
			name: "a built-in network has no Etherscan key",
			misconfigure: func(t *testing.T, _ *gorm.DB) {
				head := &atomic.Int64{}
				head.Store(100)
				t.Setenv("ETHEREUM_WALLET_MNEMONIC", compositionMnemonic)
				t.Setenv("ETHEREUM_NODE_URL", evmTestNode(t, sepoliaChainID, head)+"/rpc-path-secret")
				t.Setenv("ETHERSCAN_API_KEY", "")
			},
			leftOut: sepoliaChainID, composed: []int64{healthyEVMChainID, misconfiguredEVMChainID},
			reason: "requires an Etherscan API key",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
			fixture := newDynamicEVMFixture(t, admin, healthyEVMChainID, misconfiguredEVMChainID)
			test.misconfigure(t, admin)

			application := composeApp(t)
			requireComposed(t, application, "Bitcoin", evmChainName)
			want := make([]uuid.UUID, 0, len(test.composed))
			for _, chainID := range test.composed {
				want = append(want, evmNetworkID(chainID))
			}
			slices.SortFunc(want, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
			if got := chains.EnabledBlockchainIDs([]chains.Chain{composedChain(t, application, evmChainName)}); !slices.Equal(got, want) {
				t.Fatalf("EVM runs %v, want %v: only eip155:%d may be out", got, want, test.leftOut)
			}
			requireOnlyFailure(t, application, evmChainName,
				fmt.Sprintf("network eip155:%d", test.leftOut), test.reason)

			leftOut := evmNetworkID(test.leftOut)
			if _, issuing := application.DepositWalletAddressTypes[leftOut]; issuing {
				t.Fatal("the network left out still hands out deposit addresses nothing watches")
			}
			if checkpoints := countWhere(t, admin, "chain_sync_checkpoints", leftOut); checkpoints != 0 {
				t.Fatalf("the network left out has %d scanner checkpoints", checkpoints)
			}

			healthy := evmNetworkID(healthyEVMChainID)
			requireScans(t, application, admin, fixture.heads[healthyEVMChainID], healthy)
			requireScheduled(t, application,
				[]string{"canonical-evm-live-" + healthy.String(),
					"canonical-bitcoin-live-" + constants.GetBitcoinBlockchainID(models.BitcoinSignet).String()},
				leftOut.String())
		})
	}
}

// A chain whose own configuration or Init fails is the one left out; the others compose and run.
func TestAChainThatCannotInitializeLeavesOnlyItselfOut(t *testing.T) {
	for _, test := range []struct {
		name   string
		env    map[string]string
		reason string
	}{
		{
			name: "its configuration does not parse",
			env:  map[string]string{"BITCOIN_HISTORY_INDEX_RPS": "fast"}, reason: "BITCOIN_HISTORY_INDEX_RPS is not a number",
		},
		{
			name:   "its Init refuses",
			env:    map[string]string{"BITCOIN_WALLET_ADDRESS_TYPE": "bech32"},
			reason: "initialize: invalid bitcoin address type",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
			fixture := newDynamicEVMFixture(t, admin, healthyEVMChainID)
			for name, value := range test.env {
				t.Setenv(name, value)
			}

			application := composeApp(t)
			requireComposed(t, application, evmChainName)
			requireOnlyFailure(t, application, "Bitcoin", test.reason)
			requireScans(t, application, admin, fixture.heads[healthyEVMChainID], evmNetworkID(healthyEVMChainID))
			requireScheduled(t, application,
				[]string{"canonical-evm-live-" + evmNetworkID(healthyEVMChainID).String()},
				constants.GetBitcoinBlockchainID(models.BitcoinSignet).String())
		})
	}
}

// Dropped before its mode applies, a chain whose configuration does not read still claims this mode's network.
func TestAnUnreadableChainClaimsTheNetworkOfTheProcessMode(t *testing.T) {
	t.Setenv("BITCOIN_HISTORY_INDEX_RPS", "fast")
	var bitcoin chains.Chain
	for _, chain := range chains.All() {
		if chain.Name() == "Bitcoin" {
			bitcoin = chain
		}
	}
	_, failures, err := composeChains(context.Background(), chains.Deps{Mode: config.ModeMainnet}, []chains.Chain{bitcoin})
	want := []uuid.UUID{constants.GetBitcoinBlockchainID(models.BitcoinMainnet)}
	if err != nil || len(failures) != 1 || !strings.Contains(failures[0].Err.Error(), "BITCOIN_HISTORY_INDEX_RPS is not a number") ||
		!slices.Equal(failures[0].Networks, want) {
		t.Fatalf("failures %v (error %v), want Bitcoin's read failure claiming %s", failures, err, want)
	}
}

// The catalog only names dynamic networks' secrets: unreadable, it takes them out and nothing else.
func TestAnUnreadableProfileCatalogLeavesOutOnlyTheDynamicNetworks(t *testing.T) {
	admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	newDynamicEVMFixture(t, admin, misconfiguredEVMChainID)
	t.Setenv("EVM_DYNAMIC_NODE_PROFILES_JSON", "{")
	head := &atomic.Int64{}
	head.Store(100)
	t.Setenv("ETHEREUM_WALLET_MNEMONIC", compositionMnemonic)
	t.Setenv("ETHEREUM_NODE_URL", evmTestNode(t, sepoliaChainID, head))
	t.Setenv("ETHERSCAN_API_KEY", "catalog-test-key")
	t.Setenv("ETHERSCAN_BASE_URL", evmTestIndexer(t))

	application := composeApp(t)
	requireComposed(t, application, "Bitcoin", evmChainName)
	if got := chains.EnabledBlockchainIDs([]chains.Chain{composedChain(t, application, evmChainName)}); !slices.Equal(got, []uuid.UUID{evmNetworkID(sepoliaChainID)}) {
		t.Fatalf("EVM runs %v, want only the built-in Sepolia network", got)
	}
	var catalog, network bool
	for _, failure := range application.ChainFailures {
		reason := failure.Err.Error()
		switch {
		case failure.Chain == "dynamic EVM profile catalog" &&
			strings.Contains(reason, "EVM_DYNAMIC_NODE_PROFILES_JSON is not") && strings.Contains(reason, "recreate the api"):
			catalog = true
		case failure.Chain == evmChainName &&
			strings.Contains(reason, fmt.Sprintf("network eip155:%d", misconfiguredEVMChainID)):
			network = true
		default:
			t.Fatalf("unexpected failure %s: %v", failure.Chain, failure.Err)
		}
	}
	if !catalog || !network {
		t.Fatalf("failures = %v, want the catalog and the dynamic network it took out", application.ChainFailures)
	}
	sepolia := evmNetworkID(sepoliaChainID)
	requireScans(t, application, admin, head, sepolia)
	requireScheduled(t, application, []string{"canonical-evm-live-" + sepolia.String()},
		evmNetworkID(misconfiguredEVMChainID).String())
}

// Classified as the process's own: these still stop it rather than run without them.
func TestTheProcessStillStopsOnItsOwnFailures(t *testing.T) {
	for _, test := range []struct {
		name    string
		breakIt func(t *testing.T, admin *gorm.DB, cfg *config.Config)
		want    string
	}{
		{
			name: "its database does not answer",
			breakIt: func(_ *testing.T, _ *gorm.DB, cfg *config.Config) {
				cfg.Database.DSN = "postgres://fiatless_runtime:unused@127.0.0.1:1/fiatless?sslmode=verify-full"
			},
			want: "connect to postgres",
		},
		{
			name: "its schema is not the one it was built for",
			breakIt: func(t *testing.T, admin *gorm.DB, _ *config.Config) {
				execAdmin(t, admin, `DROP TABLE coins CASCADE`)
			},
			want: "failed to initialize database data",
		},
		{
			name: "its API keys do not parse",
			breakIt: func(_ *testing.T, _ *gorm.DB, cfg *config.Config) {
				cfg.APIAuth.KeysJSON = "not json"
			},
			want: "validate API auth config",
		},
		{
			name: "its webhook signing key is too short",
			breakIt: func(_ *testing.T, _ *gorm.DB, cfg *config.Config) {
				cfg.Webhooks.SigningKey = "c2hvcnQ"
			},
			want: "WEBHOOK_SIGNING_KEY",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
			cfg, err := config.LoadConfig()
			if err != nil {
				t.Fatalf("load the configuration: %v", err)
			}
			test.breakIt(t, admin, cfg)
			// Bounds the unreachable database's retries; every other case fails well inside it.
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			application, err := New(ctx, cfg)
			if application != nil {
				_ = application.Scheduler.Shutdown()
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("app.New = %v, want the process to stop on %q", err, test.want)
			}
		})
	}
}

// StartTasks refuses the whole plan over one chain, so a bad task set is caught while it is still that chain's.
func TestAChainWhoseTaskSetFailsIsLeftOutBeforeScheduling(t *testing.T) {
	repos := repositories.NewRepositories(testutil.NewPostgresDB(t))
	valid := taskTestChain{name: "valid", tasks: func() []tasks.Task { return []tasks.Task{validTask("one")} }}
	if err := composeChain(context.Background(), repos, valid); err != nil {
		t.Fatalf("a chain with a valid task set was refused: %v", err)
	}
	refused := validatingTaskChain{
		taskTestChain: valid,
		validate:      func([]tasks.Task) error { return context.Canceled },
	}
	if err := composeChain(context.Background(), repos, refused); err == nil ||
		!strings.Contains(err.Error(), "validate tasks") {
		t.Fatalf("a task set its chain refuses composed = %v", err)
	}
	empty := taskTestChain{name: "empty", tasks: func() []tasks.Task { return nil }}
	if err := composeChain(context.Background(), repos, empty); err == nil ||
		!strings.Contains(err.Error(), "composed no tasks") {
		t.Fatalf("a chain with no tasks composed = %v", err)
	}
}

func execAdmin(t *testing.T, admin *gorm.DB, statement string, args ...any) {
	t.Helper()
	if err := admin.Exec(statement, args...).Error; err != nil {
		t.Fatalf("%s: %v", statement, err)
	}
}

func countWhere(t *testing.T, db *gorm.DB, table string, blockchainID uuid.UUID) int64 {
	t.Helper()
	var count int64
	if err := db.Table(table).Where("blockchain_id = ?", blockchainID).Count(&count).Error; err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return count
}

func nextPosition(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) int64 {
	t.Helper()
	var next int64
	if err := db.Raw(`SELECT next_position FROM chain_sync_checkpoints WHERE blockchain_id = ?`,
		blockchainID).Scan(&next).Error; err != nil {
		t.Fatalf("read the checkpoint of %s: %v", blockchainID, err)
	}
	return next
}

func requireComposed(t *testing.T, application *App, want ...string) {
	t.Helper()
	var got []string
	for _, chain := range application.Chains {
		got = append(got, chain.Name())
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("composed %v, want %v", got, want)
	}
}

func composedChain(t *testing.T, application *App, name string) chains.Chain {
	t.Helper()
	for _, chain := range application.Chains {
		if chain.Name() == name {
			return chain
		}
	}
	t.Fatalf("%s did not compose", name)
	return nil
}

// Exactly one failure, naming its chain and why, with no secret in it: /readyz serves it unauthenticated.
func requireOnlyFailure(t *testing.T, application *App, chain string, fragments ...string) {
	t.Helper()
	if len(application.ChainFailures) != 1 {
		t.Fatalf("ChainFailures = %v, want exactly one for %s", application.ChainFailures, chain)
	}
	failure := application.ChainFailures[0]
	reason := failure.Err.Error()
	if failure.Chain != chain {
		t.Fatalf("the failure names %q, want %q: %s", failure.Chain, chain, reason)
	}
	for _, fragment := range fragments {
		if !strings.Contains(reason, fragment) {
			t.Fatalf("the recorded reason %q does not say %q", reason, fragment)
		}
	}
	for _, secret := range []string{"abandon", "rpc-path-secret", "app-indexer-key", "node.invalid/key"} {
		if strings.Contains(reason, secret) {
			t.Fatalf("the recorded reason leaked %q: %s", secret, reason)
		}
	}
}

// Before StartTasks, so the scheduler's own run cannot hold the scan lease: the survivor reads its new blocks.
func requireScans(t *testing.T, application *App, admin *gorm.DB, head *atomic.Int64, network uuid.UUID) {
	t.Helper()
	live := chainTask(t, application, evmChainName, "canonical-evm-live-"+network.String())
	before := nextPosition(t, admin, network)
	head.Add(3)
	if err := live.Do(context.Background()); err != nil {
		t.Fatalf("scan %s as the runtime role: %v", network, err)
	}
	if after := nextPosition(t, admin, network); after != before+3 {
		t.Fatalf("%s's checkpoint went %d -> %d, want its 3 new blocks", network, before, after)
	}
}

func chainTask(t *testing.T, application *App, chainName, taskName string) tasks.Task {
	t.Helper()
	provider, ok := composedChain(t, application, chainName).(chains.TaskProvider)
	if !ok {
		t.Fatalf("%s provides no tasks", chainName)
	}
	for _, task := range provider.Tasks() {
		if task.Name == taskName {
			return task
		}
	}
	t.Fatalf("%s schedules no %s", chainName, taskName)
	return tasks.Task{}
}

// After StartTasks: the survivors' lanes are scheduled and nothing names the one left out.
func requireScheduled(t *testing.T, application *App, want []string, leftOut string) {
	t.Helper()
	if err := application.StartTasks(); err != nil {
		t.Fatalf("StartTasks with one chain or network left out: %v", err)
	}
	scheduled := map[string]bool{}
	for _, job := range application.Scheduler.Jobs() {
		scheduled[job.Name()] = true
		if strings.Contains(job.Name(), leftOut) {
			t.Fatalf("job %s runs for what was left out", job.Name())
		}
	}
	for _, name := range want {
		if !scheduled[name] {
			t.Fatalf("%s is not scheduled; scheduled: %v", name, scheduled)
		}
	}
}
