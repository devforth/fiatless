package chains

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
	"github.com/tyler-smith/go-bip39"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/routes/blockchains"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	evm_wallet "github.com/devforth/fiatless/application/backend/internal/wallets/evm"
	"github.com/devforth/fiatless/application/backend/pkg/registry"
	"github.com/devforth/fiatless/application/backend/pkg/utils"
	"github.com/devforth/fiatless/application/backend/pkg/wallet"
)

// One seeding rule in both modes: Ethereum at 64, BSC at 12 and a console-added network at 12 unless set, each setting
// read for its own networks alone, and a count that is not one leaves out only its networks.
func TestEveryEVMNetworkSeedsItsDocumentedDepthInBothModes(t *testing.T) {
	t.Parallel()
	const dynamic = int64(8453)
	for _, mode := range []config.Mode{config.ModeMainnet, config.ModeTestnet} {
		ethereum, bsc := int64(1), int64(56)
		if mode == config.ModeTestnet {
			ethereum, bsc = evmSepoliaChainID, 97
		}
		for _, scenario := range []struct {
			name        string
			environment map[string]string
			// By chain ID; a chain absent here is not seeded.
			want map[int64]int64
		}{
			{"unset", nil, map[int64]int64{ethereum: 64, bsc: 12, dynamic: 12}},
			{"each set", map[string]string{
				"ETHEREUM_CANONICAL_CONFIRMATIONS": "1", "BSC_CANONICAL_CONFIRMATIONS": "1000",
				"EVM_CANONICAL_CONFIRMATIONS": "5",
			}, map[int64]int64{ethereum: 1, bsc: 1000, dynamic: 5}},
			{"one not a count", map[string]string{"BSC_CANONICAL_CONFIRMATIONS": "012"},
				map[int64]int64{ethereum: 64, dynamic: 12}},
			{"one past the ceiling", map[string]string{"EVM_CANONICAL_CONFIRMATIONS": "1001"},
				map[int64]int64{ethereum: 64, bsc: 12}},
		} {
			t.Run(string(mode)+" "+scenario.name, func(t *testing.T) {
				chain := &evmChain{registry: registry.NewRegistry(), builtinChainIDs: map[int64]bool{ethereum: true, bsc: true}}
				if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
					Target: chain.Config(), Lookuper: envconfig.MapLookuper(scenario.environment),
				}); err != nil {
					t.Fatalf("process EVM configuration: %v", err)
				}
				chain.cfg.Mode = mode
				for _, chainID := range []int64{ethereum, bsc, dynamic} {
					if err := chain.registry.RegisterEVMManager(chainID, evm_wallet.NewWalletManager(
						wallet.NewBIP44KeyGenerator(dynamicTestMnemonic, ""), nil, uuid.New(), utils.EthereumCoinType,
					)); err != nil {
						t.Fatal(err)
					}
				}
				seeded := map[int64]int64{}
				for _, seed := range chain.canonicalSeedNetworks() {
					seeded[seed.ChainID] = seed.RequiredConfirmations
				}
				if fmt.Sprint(seeded) != fmt.Sprint(scenario.want) {
					t.Fatalf("seeded %v, want %v", seeded, scenario.want)
				}
			})
		}
	}
}

// A built-in network seeds its first policy at its setting on a fresh database; a count that is not one leaves that
// network out, named in its refusal, and seeds nothing for it. Mainnet and testnet alike.
func TestABuiltinEVMNetworkSeedsItsFirstPolicyAtItsSetting(t *testing.T) {
	t.Parallel()
	for _, mode := range []config.Mode{config.ModeMainnet, config.ModeTestnet} {
		ethereum, bsc := constants.GetEthereumBlockchainID(models.EthereumMainnet), constants.GetBSCBlockchainID(models.BSCMainnet)
		ethereumChain, bscChain := int64(1), int64(56)
		if mode == config.ModeTestnet {
			ethereum, bsc = constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia), constants.GetBSCBlockchainID(models.BSCTestnet)
			ethereumChain, bscChain = evmSepoliaChainID, 97
		}
		for _, scenario := range []struct {
			name string
			// As the operator writes it.
			settings map[uuid.UUID]string
			// The text each left-out network's refusal must carry; a network absent here composes.
			refused map[uuid.UUID]string
		}{
			{"unset", nil, nil},
			{"at the bounds", map[uuid.UUID]string{ethereum: "1", bsc: "1000"}, nil},
			// Past int64 too: out of range, never "not a plain decimal"; named, never quoted.
			{"outside the bounds", map[uuid.UUID]string{ethereum: "0", bsc: "99999999999999999999"}, map[uuid.UUID]string{
				ethereum: "ETHEREUM_CANONICAL_CONFIRMATIONS is outside 1..1000",
				bsc:      "BSC_CANONICAL_CONFIRMATIONS is outside 1..1000",
			}},
			// A base-0 parser reads 0x40 as 64 and 012 as 10.
			{"not plain decimal", map[uuid.UUID]string{ethereum: "0x40", bsc: "012"}, map[uuid.UUID]string{
				ethereum: "ETHEREUM_CANONICAL_CONFIRMATIONS is not a plain decimal number",
				bsc:      "BSC_CANONICAL_CONFIRMATIONS is not a plain decimal number",
			}},
			{"one refused", map[uuid.UUID]string{bsc: "1001"}, map[uuid.UUID]string{
				bsc: "BSC_CANONICAL_CONFIRMATIONS is outside 1..1000",
			}},
		} {
			t.Run(string(mode)+" "+scenario.name, func(t *testing.T) {
				owner := testutil.NewPostgresDB(t)
				seedBuiltinBindingNetworks(t, owner)
				mnemonic := freshTestMnemonic(t)
				environment := map[string]string{
					"ETHEREUM_WALLET_MNEMONIC": mnemonic,
					"BSC_WALLET_MNEMONIC":      mnemonic,
					"BSC_NODE_URL":             evmCompositionNodeFor(t, bscChain),
					"BSC_RPS":                  "50",
				}
				for networkID, setting := range map[uuid.UUID]string{
					ethereum: "ETHEREUM_CANONICAL_CONFIRMATIONS", bsc: "BSC_CANONICAL_CONFIRMATIONS",
				} {
					profile := ethereumEnvSignerProfile
					if networkID == bsc {
						profile = bscEnvSignerProfile
					}
					address, path := seedTreasuryOf(t, mnemonic, networkID)
					seedBuiltinEVMSignerBinding(t, owner, networkID, profile, address, path)
					if written, ok := scenario.settings[networkID]; ok {
						environment[setting] = written
					}
				}

				chain := loadEVMChain(t, runtimeRoleDB(t, owner), evmCompositionNodeFor(t, ethereumChain), environment, mode)
				err := chain.Provision(context.Background())
				if (err == nil) != (len(scenario.refused) < 2) {
					t.Fatalf("Provision = %v with refusals %v", err, chain.NetworkFailures())
				}
				for networkID, fallback := range map[uuid.UUID]string{ethereum: "64", bsc: "12"} {
					want, refused := scenario.refused[networkID]
					failure := leftOutFailure(chain, networkID)
					depth, seeded := storedConfirmationDepth(t, owner, networkID)
					switch {
					case refused && (failure == nil || !strings.Contains(failure.Error(), want) ||
						!strings.Contains(failure.Error(), "recreate the api with the new environment") ||
						strings.Contains(failure.Error(), "="+scenario.settings[networkID])):
						t.Fatalf("network %s left out with %v, want a refusal saying %q", networkID, failure, want)
					case refused && seeded:
						t.Fatalf("network %s was refused but its policy was seeded at %d", networkID, depth)
					case refused:
					case failure != nil:
						t.Fatalf("network %s was left out: %v", networkID, failure)
					default:
						want := fallback
						if written, ok := scenario.settings[networkID]; ok {
							want = written
						}
						if !seeded || strconv.FormatInt(depth, 10) != want {
							t.Fatalf("network %s policy = %d (seeded %v), want %s", networkID, depth, seeded, want)
						}
					}
				}
			})
		}
	}
}

// Once written the stored policy governs: a setting changed afterwards seeds nothing and is not compared with it.
func TestAChangedSettingLeavesTheStoredPolicyAlone(t *testing.T) {
	ethereum := constants.GetEthereumBlockchainID(models.EthereumMainnet)
	owner := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, owner)
	mnemonic := freshTestMnemonic(t)
	address, path := seedTreasuryOf(t, mnemonic, ethereum)
	seedBuiltinEVMSignerBinding(t, owner, ethereum, ethereumEnvSignerProfile, address, path)
	process := runtimeRoleDB(t, owner)
	start := func(depth string) string {
		t.Helper()
		var logs bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
		defer slog.SetDefault(previous)
		chain := loadEVMChain(t, process, evmCompositionNodeFor(t, 1), map[string]string{
			"ETHEREUM_WALLET_MNEMONIC": mnemonic, "ETHEREUM_CANONICAL_CONFIRMATIONS": depth,
		}, config.ModeMainnet)
		t.Cleanup(func() { _ = chain.Close() })
		if err := chain.Provision(context.Background()); err != nil || len(chain.NetworkFailures()) != 0 {
			t.Fatalf("depth %s: Provision = %v, left out %v", depth, err, chain.NetworkFailures())
		}
		return logs.String()
	}
	start("70")
	if logged := start("96"); strings.Contains(logged, "confirmation policy") {
		t.Fatalf("a changed setting was compared with the stored policy:\n%s", logged)
	}
	if depth, _ := storedConfirmationDepth(t, owner, ethereum); depth != 70 {
		t.Fatalf("the changed setting rewrote the stored policy to %d, want the first start's 70", depth)
	}
}

// The seeding ceiling is the console door's own.
func TestTheSeedCeilingIsTheConsoleDoors(t *testing.T) {
	t.Parallel()
	if maxConfirmationCount != blockchains.MaxRequiredConfirmations {
		t.Fatalf("seeding stops at %d, the console door at %d", maxConfirmationCount, blockchains.MaxRequiredConfirmations)
	}
}

func freshTestMnemonic(t *testing.T) string {
	t.Helper()
	entropy, err := bip39.NewEntropy(128)
	if err != nil {
		t.Fatalf("draw seed entropy: %v", err)
	}
	mnemonic, err := bip39.NewMnemonic(entropy)
	if err != nil {
		t.Fatalf("encode the seed: %v", err)
	}
	return mnemonic
}

// What the process derives, so the binding matches it as the operator's reviewed one must.
func seedTreasuryOf(t *testing.T, mnemonic string, networkID uuid.UUID) (string, string) {
	t.Helper()
	generator := wallet.NewBIP44KeyGenerator(mnemonic, "")
	main, err := evm_wallet.NewWalletManager(generator, nil, networkID, utils.EthereumCoinType).GetMainWallet()
	if err != nil {
		t.Fatalf("derive the treasury of %s: %v", networkID, err)
	}
	return main.GetAddress().String(), generator.GetDerivationPath(utils.EthereumCoinType, 0, 0, 0)
}

func leftOutFailure(chain *evmChain, networkID uuid.UUID) error {
	for _, failure := range chain.NetworkFailures() {
		var leftOut *NetworkLeftOut
		if errors.As(failure, &leftOut) && leftOut.Network == networkID {
			return failure
		}
	}
	return nil
}

func storedConfirmationDepth(t *testing.T, db *gorm.DB, networkID uuid.UUID) (int64, bool) {
	t.Helper()
	var depths []int64
	if err := db.Raw(`
		SELECT policy.required_confirmation_count
		  FROM confirmation_policy_heads AS head
		  JOIN confirmation_policies AS policy
		    ON policy.id = head.policy_id AND policy.version = head.policy_version
		 WHERE head.blockchain_id = ?`, networkID).Scan(&depths).Error; err != nil {
		t.Fatalf("read the confirmation policy of %s: %v", networkID, err)
	}
	if len(depths) == 0 {
		return 0, false
	}
	return depths[0], true
}
