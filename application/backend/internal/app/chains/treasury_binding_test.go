package chains

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/ops"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	"fiatless/pkg/utils"
)

// bind-treasury binds, on every network, exactly what the server binds at its first start: after it, every family
// composes on the row it wrote without a halt, and a copy one character off binds nothing.
func TestBindTreasuryBindsWhatEveryNetworkDerives(t *testing.T) {
	ctx := context.Background()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	dynamic := seedDynamicMetaNetwork(t, db, dynamicProvisionChainID)
	environment := map[string]string{
		"TRON_NODE_ADDRESS": "127.0.0.1:1", "BITCOIN_NODE_URL": "http://127.0.0.1:1",
		"ETHEREUM_NODE_URL": newBuiltinChainIDRPCServer(t, 11155111).URL,
		"BSC_NODE_URL":      newBuiltinChainIDRPCServer(t, 97).URL,
		// The catalog's dynamic signer and node, as the api reads them.
		"DYNAMIC_PROVISION_MNEMONIC":    dynamicTestMnemonic,
		"DYNAMIC_PROVISION_RPC_URL":     newBuiltinChainIDRPCServer(t, dynamicProvisionChainID).URL,
		"DYNAMIC_PROVISION_INDEXER_KEY": "dynamic-provision-test-key",
	}
	for _, family := range []string{"ETHEREUM", "BSC", "TRON", "BITCOIN", "SOLANA", "XRPL"} {
		environment[family+"_WALLET_MNEMONIC"] = dynamicTestMnemonic
		environment[family+"_WALLET_PASSPHRASE"] = "the " + strings.ToLower(family) + " passphrase"
	}
	for name, value := range environment {
		t.Setenv(name, value)
	}
	cfg := &config.Config{Mode: config.ModeTestnet, DynamicEVM: dynamicProvisionProfiles(t, "http://127.0.0.1:1")}
	derive := Treasuries(cfg, db)

	networks := map[uuid.UUID]string{
		constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia): "ETHEREUM_WALLET_MNEMONIC",
		constants.GetBSCBlockchainID(models.BSCTestnet):                  "BSC_WALLET_MNEMONIC",
		constants.GetTronBlockchainID(models.TronTestnetNile):            "TRON_WALLET_MNEMONIC",
		constants.GetBitcoinBlockchainID(models.BitcoinSignet):           "BITCOIN_WALLET_MNEMONIC",
		constants.GetSolanaBlockchainID(models.SolanaDevnet):             "SOLANA_WALLET_MNEMONIC",
		constants.GetXRPLBlockchainID(models.XRPLTestnet):                "XRPL_WALLET_MNEMONIC",
		dynamic: "DYNAMIC_PROVISION_MNEMONIC",
	}
	for network, setting := range networks {
		treasury, err := derive(ctx, network)
		if err != nil {
			t.Fatalf("derive %s: %v", network, err)
		}
		if !strings.HasPrefix(treasury.Settings, setting) || treasury.Check(treasury.Binding.MainAddress) != nil {
			t.Fatalf("network %s derives %q from %q, want %s named and an address its own check passes", network,
				treasury.Binding.MainAddress, treasury.Settings, setting)
		}
		bind := func(address string) error {
			_, err := ops.BindTreasury(ctx, db, ops.BindTreasuryRequest{BlockchainID: network, Address: address,
				Operator: "cli:alice", Reason: "scripted install"}, derive)
			return err
		}
		if err := bind(oneCharacterOff(treasury.Binding.MainAddress)); err == nil ||
			!strings.Contains(err.Error(), "othing was bound") {
			t.Fatalf("network %s bound a copy one character off: %v", network, err)
		}
		if err := bind(treasury.Binding.MainAddress); err != nil {
			t.Fatalf("bind %s: %v", network, err)
		}
	}

	// The server's own composition, on the rows bind-treasury wrote: nothing halts and nothing is left out.
	for _, chain := range All() {
		if err := envconfig.ProcessWith(ctx, &envconfig.Config{Target: chain.Config(),
			Lookuper: envconfig.MapLookuper(environment)}); err != nil {
			t.Fatalf("process %s configuration: %v", chain.Name(), err)
		}
		if closer, ok := chain.(interface{ Close() error }); ok {
			t.Cleanup(func() { _ = closer.Close() })
		}
		enabled, err := chain.Init(Deps{Context: ctx, Mode: config.ModeTestnet, DB: db,
			Repos: repositories.NewRepositories(db), DynamicEVMProfiles: dynamicProvisionCatalog(t, "http://127.0.0.1:1"),
			DynamicEVMAdmissionTimeout: 10 * time.Second, DynamicEVMMaxNetworks: 8})
		if err != nil || !enabled {
			t.Fatalf("%s Init on the bound rows: enabled=%v err=%v", chain.Name(), enabled, err)
		}
		if reporter, ok := chain.(NetworkFailureReporter); ok && len(reporter.NetworkFailures()) > 0 {
			t.Fatalf("%s left out %v", chain.Name(), reporter.NetworkFailures())
		}
		if halts := chain.(TreasuryHaltReporter).TreasuryHalts(); len(halts) > 0 {
			t.Fatalf("%s halted on the row bind-treasury wrote: %+v", chain.Name(), halts)
		}
		// Tron compares at Provision, which needs a node: its binding is compared the way Provision does.
		if tronChain, ok := chain.(*tronChain); ok {
			signer, err := tronChain.signerBinding()
			if err != nil {
				t.Fatal(err)
			}
			if halt, err := provisioning.TreasuryHaltFor(ctx, db, tronChain.BlockchainIDs()[0], *signer); halt != nil ||
				err != nil {
				t.Fatalf("Tron halts on the row bind-treasury wrote: %v, %v", halt, err)
			}
		}
	}
	var bound int64
	if err := db.Raw(`SELECT count(*) FROM chain_signer_bindings WHERE created_by = 'cli:alice'`).
		Scan(&bound).Error; err != nil || bound != int64(len(networks)) {
		t.Fatalf("bind-treasury wrote %d bindings (%v), want %d", bound, err, len(networks))
	}

	if _, err := derive(ctx, uuid.New()); err == nil || !strings.Contains(err.Error(), "is no network a testnet "+
		"process binds") {
		t.Fatalf("derive an unknown network = %v, want it named", err)
	}
}

// Its last character swapped for another of its alphabet: no checksum or prefix rule hides it.
func oneCharacterOff(address string) string {
	last := address[len(address)-1]
	swap := byte('2')
	if last == swap {
		swap = '3'
	}
	return address[:len(address)-1] + string(swap)
}

// The seed rules and an empty seed refuse before anything derives, named by their settings.
func TestTheTerminalRefusesASeedTheServerRefuses(t *testing.T) {
	t.Setenv("BSC_WALLET_MNEMONIC", "")
	t.Setenv("TRON_WALLET_MNEMONIC",
		"abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about")
	derive := Treasuries(&config.Config{Mode: config.ModeMainnet}, testutil.NewPostgresDB(t))
	for network, says := range map[uuid.UUID]string{
		constants.GetBSCBlockchainID(models.BSCMainnet):   "BSC_WALLET_MNEMONIC is empty in this environment",
		constants.GetTronBlockchainID(models.TronMainnet): "TRON_WALLET_MNEMONIC is a public test phrase",
	} {
		if _, err := derive(context.Background(), network); err == nil || !strings.Contains(err.Error(), says) {
			t.Fatalf("derive %s = %v, want a refusal saying %q", network, err, says)
		}
	}
}

// A hand-typed EVM address that fails EIP-55 is no other seed's treasury: the drift text's next step does not exist.
func TestABuiltinBindingThatFailsItsChecksumIsRefusedAsMistyped(t *testing.T) {
	t.Parallel()
	ethereum := constants.GetEthereumBlockchainID(models.EthereumMainnet)
	address, path := deriveBuiltinBindingIdentity(t, ethereum, "")
	digit := byte('1')
	if address[2] == digit {
		digit = '2'
	}
	for mistake, stored := range map[string]string{
		"a digit changed": address[:2] + string(digit) + address[3:],
		"lower case":      strings.ToLower(address),
	} {
		t.Run(mistake, func(t *testing.T) {
			if provisioning.CheckEVMAddress(stored) == nil {
				t.Fatalf("%q passes EIP-55; the fixture no longer reproduces a typo", stored)
			}
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			now := time.Now().UTC()
			if err := db.Create(&models.ChainSignerBinding{
				BlockchainID: ethereum, SignerProfile: ethereumEnvSignerProfile, DerivationScheme: "bip44",
				CoinType: int64(utils.EthereumCoinType), MainAddress: stored, MainDerivationPath: path,
				ActivatedAt: now, CreatedBy: "operator typed it", ChangeReason: "mainnet pilot treasury", CreatedAt: now,
			}).Error; err != nil {
				t.Fatalf("store the hand-typed binding: %v", err)
			}
			err := admitBuiltinEVMSignerBinding(context.Background(), db, ethereum, ethereumEnvSignerProfile, address,
				path)
			var halt *provisioning.TreasuryHalt
			if !errors.Is(err, provisioning.ErrSignerAddressMistyped) || !errors.As(err, &halt) || halt.Bound != stored {
				t.Fatalf("admission against %q = %v, want a halt for ErrSignerAddressMistyped", stored, err)
			}
			for _, want := range []string{stored, "fails its EIP-55 checksum", "no seed derives it",
				"recreate the launch database", "fiatless bind-treasury", "never edit the row"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("refusal %q does not say %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "seed and passphrase that derive it") {
				t.Fatalf("refusal %q sends the operator after a seed that does not exist", err)
			}
		})
	}
}
