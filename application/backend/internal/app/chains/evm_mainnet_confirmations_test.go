package chains

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tyler-smith/go-bip39"
	"gorm.io/gorm"

	evmprovisioning "fiatless/internal/chainsync/evm/provisioning"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	evm_wallet "fiatless/internal/wallets/evm"
	"fiatless/pkg/registry"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

// Mainnet seeds a built-in EVM network's canonical rows itself, only at a depth approved by value and never below
// the chain's finality; the signer binding stays the operator's.
func TestMainnetSeedsABuiltinEVMNetworkAtItsApprovedDepth(t *testing.T) {
	ethereum := constants.GetEthereumBlockchainID(models.EthereumMainnet)
	bsc := constants.GetBSCBlockchainID(models.BSCMainnet)
	for _, scenario := range []struct {
		name     string
		approved map[uuid.UUID]int64
		// The text each left-out network's refusal must carry; a network absent here composes.
		refused map[uuid.UUID]string
	}{
		{"unapproved", nil, map[uuid.UUID]string{
			ethereum: "set ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED to the block count to require, at least 64",
			bsc:      "set BSC_CANONICAL_CONFIRMATIONS_APPROVED to the block count to require, at least 3",
		}},
		{"below the floor", map[uuid.UUID]int64{ethereum: 63, bsc: 2}, map[uuid.UUID]string{
			ethereum: "ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED=63 is below 64",
			bsc:      "BSC_CANONICAL_CONFIRMATIONS_APPROVED=2 is below 3",
		}},
		{"at the floor", map[uuid.UUID]int64{ethereum: 64, bsc: 3}, nil},
		// 70 is neither the testnet count (12) nor a floor, so only Ethereum's own approval can seed it.
		{"one approved", map[uuid.UUID]int64{ethereum: 70}, map[uuid.UUID]string{
			bsc: "set BSC_CANONICAL_CONFIRMATIONS_APPROVED",
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			owner := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, owner)
			mnemonic := freshTestMnemonic(t)
			environment := map[string]string{
				"ETHEREUM_WALLET_MNEMONIC":        mnemonic,
				"BSC_WALLET_MNEMONIC":             mnemonic,
				"BSC_NODE_URL":                    evmCompositionNodeFor(t, 56),
				"BSC_RPS":                         "50",
				"EVM_CANONICAL_TERMINAL_VERIFIER": "node_state",
				"ETHERSCAN_API_KEY":               "",
			}
			for networkID, setting := range map[uuid.UUID]string{
				ethereum: "ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED", bsc: "BSC_CANONICAL_CONFIRMATIONS_APPROVED",
			} {
				profile := ethereumEnvSignerProfile
				if networkID == bsc {
					profile = bscEnvSignerProfile
				}
				address, path := mainnetTreasuryOf(t, mnemonic, networkID)
				seedBuiltinEVMSignerBinding(t, owner, networkID, profile, address, path)
				if approved, ok := scenario.approved[networkID]; ok {
					environment[setting] = strconv.FormatInt(approved, 10)
				}
			}

			chain := loadEVMChain(t, runtimeRoleDB(t, owner), evmCompositionNodeFor(t, 1), environment, config.ModeMainnet)
			err := chain.Provision(context.Background())
			if (err == nil) != (len(scenario.refused) < 2) {
				t.Fatalf("Provision = %v with refusals %v", err, chain.NetworkFailures())
			}
			for _, networkID := range []uuid.UUID{ethereum, bsc} {
				want, refused := scenario.refused[networkID]
				failure := leftOutFailure(chain, networkID)
				switch {
				case refused && (failure == nil || !strings.Contains(failure.Error(), want)):
					t.Fatalf("network %s left out with %v, want a refusal saying %q", networkID, failure, want)
				case refused:
					if depth, seeded := storedConfirmationDepth(t, owner, networkID); seeded {
						t.Fatalf("network %s was refused but its policy was seeded at %d", networkID, depth)
					}
				case failure != nil:
					t.Fatalf("approved network %s was left out: %v", networkID, failure)
				default:
					depth, seeded := storedConfirmationDepth(t, owner, networkID)
					if !seeded || depth != scenario.approved[networkID] {
						t.Fatalf("network %s policy = %d (seeded %v), want the approved %d",
							networkID, depth, seeded, scenario.approved[networkID])
					}
					var source string
					if err := owner.Raw(`
						SELECT state.verification->>'source'
						  FROM chain_asset_states AS state
						  JOIN chain_assets AS asset ON asset.id = state.chain_asset_id
						 WHERE asset.blockchain_id = ? AND asset.standard = 'native' AND state.state = 'active'
					`, networkID).Scan(&source).Error; err != nil || source != "provisioning:evm" {
						t.Fatalf("network %s native asset verified by %q (%v), want an active one from provisioning:evm",
							networkID, source, err)
					}
				}
			}
		})
	}
}

// Mainnet seeds no dynamic network (an operator's SQL step) and no unapproved built-in; testnet seeds all.
func TestMainnetNeverSeedsADynamicEVMNetwork(t *testing.T) {
	chain := &evmChain{
		cfg:             evmConfig{Mode: config.ModeMainnet, CanonicalConfirmations: 12, EthereumConfirmationsApproved: 64},
		registry:        registry.NewRegistry(),
		builtinChainIDs: map[int64]bool{1: true, 56: true},
	}
	for chainID, networkID := range map[int64]uuid.UUID{
		1: constants.GetEthereumBlockchainID(models.EthereumMainnet), 56: constants.GetBSCBlockchainID(models.BSCMainnet),
		8453: uuid.New(),
	} {
		if err := chain.registry.RegisterEVMManager(chainID, evm_wallet.NewWalletManager(
			wallet.NewBIP44KeyGenerator(freshTestMnemonic(t), ""), nil, nil, networkID, utils.EthereumCoinType,
		)); err != nil {
			t.Fatal(err)
		}
	}
	seeds := chain.canonicalSeedNetworks()
	if len(seeds) != 1 || seeds[0].ChainID != 1 || seeds[0].RequiredConfirmations != 64 {
		t.Fatalf("mainnet seeds %+v, want Ethereum alone at its approved 64", seeds)
	}
	chain.cfg.Mode = config.ModeTestnet
	seeds = chain.canonicalSeedNetworks()
	if len(seeds) != 3 || slices.ContainsFunc(seeds, func(seed evmprovisioning.Network) bool {
		return seed.RequiredConfirmations != 12
	}) {
		t.Fatalf("testnet seeds %+v, want every network at EVM_CANONICAL_CONFIRMATIONS", seeds)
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
func mainnetTreasuryOf(t *testing.T, mnemonic string, networkID uuid.UUID) (string, string) {
	t.Helper()
	generator := wallet.NewBIP44KeyGenerator(mnemonic, "")
	main, err := evm_wallet.NewWalletManager(generator, nil, nil, networkID, utils.EthereumCoinType).GetMainWallet()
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
