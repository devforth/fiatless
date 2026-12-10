package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	bip39 "github.com/tyler-smith/go-bip39"
	"google.golang.org/grpc"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/builtins"
	evmprovisioning "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/provisioning"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	evm_wallet "github.com/devforth/fiatless/application/backend/internal/wallets/evm"
	"github.com/devforth/fiatless/application/backend/internal/wallets/tron"
	"github.com/devforth/fiatless/application/backend/pkg/proto/tron/api"
	"github.com/devforth/fiatless/application/backend/pkg/proto/tron/core"
	"github.com/devforth/fiatless/application/backend/pkg/utils"
	"github.com/devforth/fiatless/application/backend/pkg/wallet"
)

// Every process warns once per seed it holds, testnet included, naming the network and the setting only; the seed
// report names the variable each dynamic signer profile reads.
func TestATestnetProcessIsWarnedOnceAboutEachSeedItHolds(t *testing.T) {
	admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	newDynamicEVMFixture(t, admin, healthyEVMChainID)
	cfg, err := config.LoadConfig()
	if err != nil {
		t.Fatalf("load the configuration: %v", err)
	}
	output := captureProcessOutput(t)
	application, err := New(context.Background(), cfg)
	output.restoreStreams()
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(func() { _ = application.Scheduler.Shutdown() })

	type warning struct{ Level, Msg, Network, Setting string }
	var warned []warning
	for _, line := range strings.Split(output.read(), "\n") {
		var entry warning
		if json.Unmarshal([]byte(line), &entry) == nil && strings.Contains(entry.Msg, "wallet seed phrase") {
			warned = append(warned, warning{Level: entry.Level, Network: entry.Network, Setting: entry.Setting})
		}
	}
	want := []warning{
		{Level: "WARN", Network: "Bitcoin", Setting: "BITCOIN_WALLET_MNEMONIC"},
		{Level: "WARN", Network: "dynamic EVM signer profile app-signer", Setting: "APP_DYNAMIC_MNEMONIC"},
	}
	if !slices.Equal(warned, want) {
		t.Fatalf("testnet seed warnings = %+v, want one per held seed %+v", warned, want)
	}
	requireSeedUnsaid(t, output.read(), compositionMnemonic)
	held := chains.DynamicHeldSeeds(application.DynamicEVMProfiles, config.ModeTestnet)
	wantHeld := []chains.HeldSeed{{Network: "dynamic EVM signer profile app-signer", Setting: "APP_DYNAMIC_MNEMONIC"}}
	if !slices.Equal(held, wantHeld) {
		t.Fatalf("held seeds = %v, want %v", held, wantHeld)
	}
}

// No word of the seed: none of compositionMnemonic's is one the process says on its own.
func requireSeedUnsaid(t *testing.T, log, seed string) {
	t.Helper()
	for _, word := range strings.Fields(seed) {
		if regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(word) + `\b`).MatchString(log) {
			t.Fatalf("the process log says %q, a word of the seed", word)
		}
	}
}

// A testnet seed a standard wallet would not restore, or a published one, is left out by name, as on mainnet.
func TestATestnetSeedAWalletWouldNotRestoreOrAPublicOneIsLeftOutByName(t *testing.T) {
	for name, tc := range map[string]struct{ seed, refusal string }{
		"tabs": {strings.Join(strings.Fields(compositionMnemonic), "\t"),
			"BITCOIN_WALLET_MNEMONIC must be its words separated by single spaces; check the value in your secret manager"},
		"a public phrase": {"test test test test test test test test test test test junk",
			"BITCOIN_WALLET_MNEMONIC is a public test phrase; generate a fresh seed offline"},
	} {
		t.Run(name, func(t *testing.T) {
			composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
			t.Setenv("BITCOIN_WALLET_MNEMONIC", tc.seed)
			cfg, err := config.LoadConfig()
			if err != nil {
				t.Fatalf("load the configuration: %v", err)
			}
			output := captureProcessOutput(t)
			application, err := New(context.Background(), cfg)
			output.restoreStreams()
			if err != nil {
				t.Fatalf("app.New: %v", err)
			}
			t.Cleanup(func() { _ = application.Scheduler.Shutdown() })
			requireOnlyFailure(t, application, "Bitcoin", tc.refusal)
			requireSeedUnsaid(t, output.read(), compositionMnemonic)
		})
	}
}

const (
	LeakCheckPassphrase = "fiatless-leak-check-passphrase"
	LeakCheckAPIKey     = "fiatless-leak-check-api-key"
)

// From fixed entropy, so it is on no public list (mainnet refuses those), and no word of it is one the
// process says on its own.
var LeakCheckSeed = func() string {
	entropy, _ := hex.DecodeString("97525d6fffc11dd451a0bc0f49c0a214")
	phrase, err := bip39.NewMnemonic(entropy)
	if err != nil {
		panic(err)
	}
	return phrase
}()

// A mainnet process holding seed for every family through app.New: with LeakCheckSeed, its passphrase and the
// treasuries bound, the launch networks' money lanes compose and the rest are refused. Returns the owner connection
// and the process's own output.
func ComposeMainnetHoldingSeeds(t *testing.T, seed, passphrase string, bound bool) (*App, *gorm.DB, func() string) {
	t.Helper()
	ctx := context.Background()
	admin := testutil.NewPostgresDB(t)
	if err := builtins.Seed(ctx, repositories.NewRepositories(admin)); err != nil {
		t.Fatalf("seed the built-in networks: %v", err)
	}
	if bound {
		auditMainnetCustody(t, admin)
	}

	digest := sha256.Sum256([]byte(LeakCheckAPIKey))
	t.Setenv("MODE", string(config.ModeMainnet))
	t.Setenv("DATABASE_DSN", testutil.PostgresVerifiedRoleDSN(t, admin, testutil.PostgresRuntimeRole))
	t.Setenv("API_AUTH_KEYS_JSON", fmt.Sprintf(`[{"id":"leak-check","sha256":%q,"scopes":[`+
		`"ledger:read","wallets:write","payouts:write","webhooks:manage",`+
		`"admin:metrics","admin:chains","admin:sweep"]}]`, hex.EncodeToString(digest[:])))
	// Mainnet refuses to start without one.
	t.Setenv("WEBHOOK_SIGNING_KEY", strings.Repeat("A", 43))
	// Local fake nodes: the shipped 10 reads a second only paces each start (pkg/httpclient tests the limiter).
	for _, setting := range []string{"ETHEREUM_RPS", "BSC_RPS", "TRON_RPS"} {
		t.Setenv(setting, "1000")
	}
	for _, family := range []string{"ETHEREUM", "BSC", "TRON", "BITCOIN", "SOLANA", "XRPL", "LEAK_CHECK_DYNAMIC"} {
		t.Setenv(family+"_WALLET_MNEMONIC", seed)
		t.Setenv(family+"_WALLET_PASSPHRASE", passphrase)
	}
	// No network uses it, yet its seed is in this process.
	t.Setenv("EVM_DYNAMIC_SIGNER_PROFILES_JSON", `[{"id":"leak-check","environment":"mainnet",`+
		`"mnemonic_env":"LEAK_CHECK_DYNAMIC_WALLET_MNEMONIC","passphrase_env":"LEAK_CHECK_DYNAMIC_WALLET_PASSPHRASE"}]`)
	head := &atomic.Int64{}
	head.Store(100)
	t.Setenv("ETHEREUM_NODE_URL", evmTestNode(t, 1, head))
	t.Setenv("BSC_NODE_URL", evmTestNode(t, 56, head))
	t.Setenv("EVM_OUTBOUND_ENABLED", "true")
	tronNode := mainnetTronNode(t)
	t.Setenv("TRON_NODE_ADDRESS", tronNode)
	t.Setenv("TRON_SOLIDITY_NODE_ADDRESS", tronNode)
	t.Setenv("TRONSCAN_BASE_URL", "http://127.0.0.1:1")
	t.Setenv("TRON_OUTBOUND_ENABLED", "true")
	// Nodes that refuse every call, so their seed reaches an error path instead.
	for _, family := range []string{"BITCOIN", "SOLANA", "XRPL"} {
		t.Setenv(family+"_NODE_URL", "http://127.0.0.1:1")
		t.Setenv(family+"_OUTBOUND_ENABLED", "true")
	}
	application, read := RestartMainnet(t)
	return application, admin, read
}

// A start on the environment ComposeMainnetHoldingSeeds set, as changed since; returns the process's own output.
func RestartMainnet(t *testing.T) (*App, func() string) {
	t.Helper()
	cfg, err := config.LoadConfig()
	if err != nil {
		t.Fatalf("load the mainnet configuration: %v", err)
	}
	output := captureProcessOutput(t)
	application, err := New(context.Background(), cfg)
	output.restoreStreams()
	if err != nil {
		t.Fatalf("app.New on mainnet: %v", err)
	}
	t.Cleanup(func() { _ = application.Scheduler.Shutdown() })
	return application, output.read
}

// The audited mainnet step: bindings for the seed's own treasury addresses, and EVM's canonical rows.
func auditMainnetCustody(t *testing.T, admin *gorm.DB) {
	t.Helper()
	generator := wallet.NewBIP44KeyGenerator(LeakCheckSeed, LeakCheckPassphrase)
	bind := func(networkID uuid.UUID, profile string, coinType uint32, address, path string) {
		if err := admin.Exec(`
			INSERT INTO chain_signer_bindings (
				blockchain_id, signer_profile, derivation_scheme, coin_type,
				main_address, main_derivation_path, activated_at, created_by,
				change_reason, created_at
			) VALUES (?, ?, 'bip44', ?, ?, ?, CURRENT_TIMESTAMP, 'test',
				'mainnet custody fixture', CURRENT_TIMESTAMP)
		`, networkID, profile, int64(coinType), address, path).Error; err != nil {
			t.Fatalf("bind %s: %v", networkID, err)
		}
	}
	evmNetworks := []struct {
		chainID int64
		id      uuid.UUID
		profile string
	}{
		{1, constants.GetEthereumBlockchainID(models.EthereumMainnet), "ethereum-env"},
		{56, constants.GetBSCBlockchainID(models.BSCMainnet), "bsc-env"},
	}
	var audited []evmprovisioning.Network
	for _, network := range evmNetworks {
		main, err := evm_wallet.NewWalletManager(
			generator, nil, network.id, utils.EthereumCoinType).GetMainWallet()
		if err != nil {
			t.Fatalf("derive the treasury of eip155:%d: %v", network.chainID, err)
		}
		bind(network.id, network.profile, utils.EthereumCoinType, main.GetAddress().String(),
			generator.GetDerivationPath(utils.EthereumCoinType, 0, 0, 0))
		audited = append(audited, evmprovisioning.Network{
			BlockchainID: network.id, ChainID: network.chainID,
			NativeDecimals: 18, RequiredConfirmations: 12,
		})
	}
	if err := evmprovisioning.SeedEVMCanonical(
		context.Background(), admin, audited, "mainnet-leak-check"); err != nil {
		t.Fatalf("perform the audited mainnet canonical EVM step: %v", err)
	}
	manager := tron.NewWalletManager(generator, nil, models.TronMainnet)
	main, err := manager.GetMainWallet()
	if err != nil {
		t.Fatalf("derive the Tron treasury: %v", err)
	}
	bind(constants.GetTronBlockchainID(models.TronMainnet), "local", utils.TronCoinType,
		main.GetAddress().String(), manager.MainDerivationPath())
}

// A gRPC node on Tron mainnet: its genesis id ends in the CAIP-2 reference.
type mainnetTronWallet struct {
	api.UnimplementedWalletServer
	blocks map[int64]*api.BlockExtention
}

func (n *mainnetTronWallet) GetNowBlock2(context.Context, *api.EmptyMessage) (*api.BlockExtention, error) {
	return n.blocks[1], nil
}

func (n *mainnetTronWallet) GetBlockByNum2(
	_ context.Context, request *api.NumberMessage,
) (*api.BlockExtention, error) {
	if block, ok := n.blocks[request.GetNum()]; ok {
		return block, nil
	}
	return &api.BlockExtention{}, nil
}

func (n *mainnetTronWallet) GetTransactionInfoByBlockNum(
	context.Context, *api.NumberMessage,
) (*api.TransactionInfoList, error) {
	return &api.TransactionInfoList{}, nil
}

// As mainnet TronGrid answers: vm.supportConstant on.
func (n *mainnetTronWallet) GetNodeInfo(context.Context, *api.EmptyMessage) (*core.NodeInfo, error) {
	return &core.NodeInfo{ConfigNodeInfo: &core.NodeInfo_ConfigNodeInfo{SupportConstant: true}}, nil
}

func mainnetTronNode(t *testing.T) string {
	t.Helper()
	suffix, err := hex.DecodeString(strings.TrimPrefix(tronruntime.MainnetReference, "0x"))
	if err != nil || len(suffix) != 4 {
		t.Fatalf("decode the Tron mainnet reference: %v", err)
	}
	genesis, next := make([]byte, 32), make([]byte, 32)
	copy(genesis[28:], suffix)
	next[31] = 1
	header := func(number int64, parent []byte) *core.BlockHeader {
		return &core.BlockHeader{RawData: &core.BlockHeaderRaw{
			Number: number, ParentHash: parent, Timestamp: time.Now().Add(-time.Minute).UnixMilli(),
		}}
	}
	node := &mainnetTronWallet{blocks: map[int64]*api.BlockExtention{
		0: {Blockid: genesis, BlockHeader: header(0, make([]byte, 32))},
		1: {Blockid: next, BlockHeader: header(1, genesis)},
	}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for the Tron node: %v", err)
	}
	server := grpc.NewServer()
	api.RegisterWalletServer(server, node)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return listener.Addr().String()
}

type capturedOutput struct {
	file           *os.File
	stdout, stderr *os.File
}

// Until restored, the process's streams go to a file; applog keeps writing to the handle it was given.
func captureProcessOutput(t *testing.T) *capturedOutput {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "process.log"))
	if err != nil {
		t.Fatalf("create the process log: %v", err)
	}
	captured := &capturedOutput{file: file, stdout: os.Stdout, stderr: os.Stderr}
	os.Stdout, os.Stderr = file, file
	t.Cleanup(func() {
		captured.restoreStreams()
		applog.Init(slog.LevelInfo)
		_ = file.Close()
	})
	return captured
}

func (c *capturedOutput) restoreStreams() { os.Stdout, os.Stderr = c.stdout, c.stderr }

func (c *capturedOutput) read() string {
	data, err := os.ReadFile(c.file.Name())
	if err != nil {
		return "unreadable process log: " + err.Error()
	}
	return string(data)
}
