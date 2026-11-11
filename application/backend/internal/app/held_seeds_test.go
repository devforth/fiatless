package app

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	bip39 "github.com/tyler-smith/go-bip39"
	"google.golang.org/grpc"
	"gorm.io/gorm"

	"fiatless/internal/app/chains"
	"fiatless/internal/applog"
	evmprovisioning "fiatless/internal/chainsync/evm/provisioning"
	tronruntime "fiatless/internal/chainsync/tron/runtime"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	evm_wallet "fiatless/internal/wallets/evm"
	"fiatless/internal/wallets/tron"
	"fiatless/pkg/proto/tron/api"
	"fiatless/pkg/proto/tron/core"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

// Testnet startup stays as it was; the seed report names the variable each dynamic signer profile reads.
func TestATestnetProcessIsNotWarnedAboutItsSeeds(t *testing.T) {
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

	if log := output.read(); !strings.Contains(log, "canonical EVM runtime provisioned") ||
		strings.Contains(log, "wallet seed phrase") || strings.Contains(log, "seed setting") {
		t.Fatalf("testnet startup must log as before, with no seed warning:\n%s", log)
	}
	held := chains.DynamicHeldSeeds(application.DynamicEVMProfiles, config.ModeTestnet)
	want := []chains.HeldSeed{{Network: "dynamic EVM signer profile app-signer", Setting: "APP_DYNAMIC_MNEMONIC"}}
	if !slices.Equal(held, want) {
		t.Fatalf("held seeds = %v, want %v", held, want)
	}
}

// A testnet seed a standard wallet would not restore derives as before, with one warning naming its setting.
func TestATestnetSeedAWalletWouldNotRestoreIsWarnedAboutOnce(t *testing.T) {
	composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	t.Setenv("BITCOIN_WALLET_MNEMONIC", strings.Join(strings.Fields(compositionMnemonic), "\t"))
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

	composedChain(t, application, "Bitcoin")
	var warned []string
	for _, line := range strings.Split(output.read(), "\n") {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, " setting=") {
			warned = append(warned, line)
		}
	}
	const want = `network=Bitcoin setting=BITCOIN_WALLET_MNEMONIC reason="BITCOIN_WALLET_MNEMONIC must be ` +
		`its words separated by single spaces; check the value in your secret manager and recreate the api with the ` +
		`new environment"`
	if len(warned) != 1 || !strings.HasSuffix(warned[0], want) {
		t.Fatalf("testnet seed warnings = %q, want one ending %s", warned, want)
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
// treasuries bound, the pilot's money lanes compose and the rest are refused. Returns the owner connection and the
// process's own output.
func ComposeMainnetHoldingSeeds(t *testing.T, seed, passphrase string, bound bool) (*App, *gorm.DB, func() string) {
	t.Helper()
	ctx := context.Background()
	admin := testutil.NewPostgresDB(t)
	if err := constants.InitDatabaseData(ctx, repositories.NewRepositories(admin)); err != nil {
		t.Fatalf("seed the built-in networks: %v", err)
	}
	if bound {
		auditMainnetCustody(t, admin)
	}

	digest := sha256.Sum256([]byte(LeakCheckAPIKey))
	t.Setenv("MODE", string(config.ModeMainnet))
	t.Setenv("DATABASE_DSN", verifiedDatabaseDSN(t, admin))
	t.Setenv("API_AUTH_KEYS_JSON", fmt.Sprintf(`[{"id":"leak-check","sha256":%q,"scopes":[`+
		`"ledger:read","wallets:write","withdrawals:write","webhooks:manage",`+
		`"admin:metrics","admin:chains","admin:sweep"]}]`, hex.EncodeToString(digest[:])))
	// Mainnet refuses to start without one.
	t.Setenv("WEBHOOK_SIGNING_KEY", strings.Repeat("A", 43))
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
	t.Setenv("EVM_CANONICAL_TERMINAL_VERIFIER", "node_state")
	t.Setenv("EVM_OUTBOUND_ENABLED", "true")
	t.Setenv("EVM_OUTBOUND_POLICIES_JSON", "["+mainnetPayoutPolicy(1)+","+mainnetPayoutPolicy(56)+"]")
	t.Setenv("EVM_SWEEP_ENABLED", "true")
	t.Setenv("ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED", "64")
	t.Setenv("BSC_CANONICAL_CONFIRMATIONS_APPROVED", "12")
	tronNode := mainnetTronNode(t)
	t.Setenv("TRON_NODE_ADDRESS", tronNode)
	t.Setenv("TRON_SOLIDITY_NODE_ADDRESS", tronNode)
	t.Setenv("TRON_CANONICAL_CONFIRMATIONS_APPROVED", "25")
	t.Setenv("TRONSCAN_BASE_URL", "http://127.0.0.1:1")
	t.Setenv("TRON_OUTBOUND_ENABLED", "true")
	t.Setenv("TRON_SWEEP_ENABLED", "true")
	// Refused on mainnet, so their seed reaches an error path instead.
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

func mainnetPayoutPolicy(chainID int64) string {
	return fmt.Sprintf(`{"chain_id":%d,"gas_headroom_bps":12000,"base_fee_headroom_bps":15000,`+
		`"slow_fee_multiplier_bps":10000,"normal_fee_multiplier_bps":12000,"fast_fee_multiplier_bps":15000,`+
		`"maximum_gas_limit":1000000,"maximum_fee_per_gas_atomic":"100000000000",`+
		`"maximum_total_fee_atomic":"1000000000000000"}`, chainID)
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
			generator, nil, nil, network.id, utils.EthereumCoinType).GetMainWallet()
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
	manager := tron.NewWalletManager(generator, nil, nil, models.TronMainnet)
	main, err := manager.GetMainWallet()
	if err != nil {
		t.Fatalf("derive the Tron treasury: %v", err)
	}
	bind(constants.GetTronBlockchainID(models.TronMainnet), "local", utils.TronCoinType,
		main.GetAddress().String(), manager.MainDerivationPath())
}

// Terminates TLS in front of the test database, so mainnet's sslmode=verify-full connects.
func verifiedDatabaseDSN(t *testing.T, admin *gorm.DB) string {
	t.Helper()
	plain, err := pgconn.ParseConfig(testutil.PostgresRoleDSN(t, admin, testutil.PostgresRuntimeRole))
	if err != nil {
		t.Fatalf("parse the test database DSN: %v", err)
	}
	upstream := net.JoinHostPort(plain.Host, strconv.Itoa(int(plain.Port)))
	// httptest's certificate names 127.0.0.1, and TestMain made the system roots trust it.
	server := httptest.NewTLSServer(http.NotFoundHandler())
	certificate := server.TLS.Certificates[0]
	server.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for the database TLS proxy: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go relayVerifiedDatabase(client, upstream, certificate)
		}
	}()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	return fmt.Sprintf("host=127.0.0.1 port=%s user=%s password=%s dbname=%s sslmode=verify-full TimeZone=UTC",
		port, plain.User, plain.Password, plain.Database)
}

// Answers the client's SSLRequest, then relays the decrypted stream to the plaintext database.
func relayVerifiedDatabase(client net.Conn, upstream string, certificate tls.Certificate) {
	defer client.Close()
	if _, err := io.ReadFull(client, make([]byte, 8)); err != nil {
		return
	}
	if _, err := client.Write([]byte{'S'}); err != nil {
		return
	}
	secure := tls.Server(client, &tls.Config{Certificates: []tls.Certificate{certificate}})
	database, err := net.Dial("tcp", upstream)
	if err != nil {
		return
	}
	defer database.Close()
	go func() {
		_, _ = io.Copy(database, secure)
		_ = database.Close()
	}()
	_, _ = io.Copy(secure, database)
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
		applog.Init(true, slog.LevelInfo)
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
