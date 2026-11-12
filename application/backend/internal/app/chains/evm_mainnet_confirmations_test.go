package chains

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tyler-smith/go-bip39"
	"gorm.io/gorm"

	evmprovisioning "fiatless/internal/chainsync/evm/provisioning"
	chainprovisioning "fiatless/internal/chainsync/provisioning"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/routes/blockchains"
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
		name string
		// As the operator writes it.
		approved map[uuid.UUID]string
		// The text each left-out network's refusal must carry; a network absent here composes.
		refused map[uuid.UUID]string
	}{
		{"unapproved", nil, map[uuid.UUID]string{
			ethereum: "set ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED to the block count to require, at least 64",
			bsc:      "set BSC_CANONICAL_CONFIRMATIONS_APPROVED to the block count to require, at least 3",
		}},
		{"below the floor", map[uuid.UUID]string{ethereum: "63", bsc: "2"}, map[uuid.UUID]string{
			ethereum: "ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED is below 64",
			bsc:      "BSC_CANONICAL_CONFIRMATIONS_APPROVED is below 3",
		}},
		{"at the floor", map[uuid.UUID]string{ethereum: "64", bsc: "3"}, nil},
		{"at the ceiling", map[uuid.UUID]string{ethereum: "1000", bsc: "1000"}, nil},
		// Past int64 too: out of range, never "not a plain decimal"; named, never quoted.
		{"above the ceiling", map[uuid.UUID]string{ethereum: "1001", bsc: "99999999999999999999"}, map[uuid.UUID]string{
			ethereum: "ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED is above 1000",
			bsc:      "BSC_CANONICAL_CONFIRMATIONS_APPROVED is above 1000",
		}},
		// 70 is neither the testnet count (12) nor a floor, so only Ethereum's own approval can seed it.
		{"one approved", map[uuid.UUID]string{ethereum: "70"}, map[uuid.UUID]string{
			bsc: "set BSC_CANONICAL_CONFIRMATIONS_APPROVED",
		}},
		// A base-0 parser reads 0x40 as 64 and 012 as 10.
		{"not plain decimal", map[uuid.UUID]string{ethereum: "0x40", bsc: "012"}, map[uuid.UUID]string{
			ethereum: `ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED is not a plain decimal number`,
			bsc:      `BSC_CANONICAL_CONFIRMATIONS_APPROVED is not a plain decimal number`,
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
					environment[setting] = approved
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
				case refused && (failure == nil || !strings.Contains(failure.Error(), want) ||
					!strings.Contains(failure.Error(), "recreate the api with the new environment") ||
					scenario.approved[networkID] != "" && strings.Contains(failure.Error(), "="+scenario.approved[networkID])):
					t.Fatalf("network %s left out with %v, want a refusal saying %q", networkID, failure, want)
				case refused:
					if depth, seeded := storedConfirmationDepth(t, owner, networkID); seeded {
						t.Fatalf("network %s was refused but its policy was seeded at %d", networkID, depth)
					}
				case failure != nil:
					t.Fatalf("approved network %s was left out: %v", networkID, failure)
				default:
					depth, seeded := storedConfirmationDepth(t, owner, networkID)
					if !seeded || strconv.FormatInt(depth, 10) != scenario.approved[networkID] {
						t.Fatalf("network %s policy = %d (seeded %v), want the approved %s",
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

// Once written the stored policy governs: an approval that differs from its count is named, never refused.
func TestAChangedApprovalIsNamedWhileTheStoredPolicyGoverns(t *testing.T) {
	ethereum := constants.GetEthereumBlockchainID(models.EthereumMainnet)
	owner := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, owner)
	mnemonic := freshTestMnemonic(t)
	address, path := mainnetTreasuryOf(t, mnemonic, ethereum)
	seedBuiltinEVMSignerBinding(t, owner, ethereum, ethereumEnvSignerProfile, address, path)
	startIn := func(mode config.Mode, db *gorm.DB, chainID int64, approved string) []map[string]any {
		t.Helper()
		var logs bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
		defer slog.SetDefault(previous)
		chain := loadEVMChain(t, db, evmCompositionNodeFor(t, chainID), map[string]string{
			"ETHEREUM_WALLET_MNEMONIC": mnemonic, "EVM_CANONICAL_TERMINAL_VERIFIER": "node_state",
			"ETHERSCAN_API_KEY": "", "ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED": approved,
		}, mode)
		t.Cleanup(func() { _ = chain.Close() })
		if err := chain.Provision(context.Background()); err != nil || len(chain.NetworkFailures()) != 0 {
			t.Fatalf("approval %s: Provision = %v, left out %v", approved, err, chain.NetworkFailures())
		}
		return confirmationPolicyWarnings(logs.String())
	}
	// One process: its composition retries reuse the startup's database handle.
	process := runtimeRoleDB(t, owner)
	start := func(approved string) []map[string]any {
		t.Helper()
		return startIn(config.ModeMainnet, process, 1, approved)
	}

	if warnings := start("64"); len(warnings) != 0 {
		t.Fatalf("the seeding start warned %v", warnings)
	}
	warnings := start("96")
	if len(warnings) != 1 || warnings[0]["setting"] != "ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED" ||
		warnings[0]["approved"] != float64(96) || warnings[0]["stored"] != float64(64) ||
		!strings.Contains(fmt.Sprint(warnings[0]["msg"]), "canonical-evm-runtime-provisioning.md, section 4") {
		t.Fatalf("a changed approval was named %v, want one WARN naming the setting, both counts and section 4",
			warnings)
	}
	if depth, _ := storedConfirmationDepth(t, owner, ethereum); depth != 64 {
		t.Fatalf("the changed approval rewrote the stored policy to %d", depth)
	}
	// A composition retry provisions a fresh copy in the same process: once per (network, approved, stored).
	if warnings := start("96"); len(warnings) != 0 {
		t.Fatalf("the same change warned again in this process: %v", warnings)
	}
	if warnings := start("97"); len(warnings) != 1 || warnings[0]["approved"] != float64(97) {
		t.Fatalf("another change was named %v, want its own WARN", warnings)
	}
	// The next process, a restart, names it again.
	if warnings := startIn(config.ModeMainnet, runtimeRoleDB(t, owner), 1, "96"); len(warnings) != 1 {
		t.Fatalf("a restart named the change %v, want one WARN", warnings)
	}
	if warnings := start("64"); len(warnings) != 0 {
		t.Fatalf("an approval equal to the stored count warned %v", warnings)
	}

	// The runbook's rotation to finalized_tag: no count to differ from.
	rotated := chainprovisioning.ConfirmationPolicyID(ethereum, 2)
	// One clock read: two are taken in column order, activated_at first, and its CHECK refuses one a tick earlier.
	if err := owner.Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		INSERT INTO confirmation_policies (id, blockchain_id, version, mode, target_phase,
		       created_by, change_reason, activated_at, created_at)
		SELECT ?, ?, 2, 'finalized_tag', 'finalized', 'test', 'reviewed rotation', db_time.now, db_time.now
		  FROM db_time`,
		rotated, ethereum).Error; err != nil {
		t.Fatalf("write the finalized_tag policy: %v", err)
	}
	if err := owner.Exec(`
		UPDATE confirmation_policy_heads
		   SET policy_id = ?, policy_version = 2, activated_by = 'test', activation_reason = 'reviewed rotation',
		       activated_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE blockchain_id = ?`, rotated, ethereum).Error; err != nil {
		t.Fatalf("rotate the policy head to finalized_tag: %v", err)
	}
	if warnings := start("96"); len(warnings) != 0 {
		t.Fatalf("a finalized_tag head warned %v", warnings)
	}

	// Testnet seeds EVM_CANONICAL_CONFIRMATIONS and never reads an approval.
	testnet := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, testnet)
	if warnings := startIn(config.ModeTestnet, testnet, evmSepoliaChainID, "96"); len(warnings) != 0 {
		t.Fatalf("testnet compared an approval with its stored policy: %v", warnings)
	}
}

// The approval's ceiling is the console door's own.
func TestTheApprovalCeilingIsTheConsoleDoors(t *testing.T) {
	if maxConfirmationCount != blockchains.MaxRequiredConfirmations {
		t.Fatalf("approvals stop at %d, the console door at %d", maxConfirmationCount, blockchains.MaxRequiredConfirmations)
	}
}

// Testnet seeds every EVM network at EVM_CANONICAL_CONFIRMATIONS, read as written and within 1..1000.
func TestTestnetEVMDepthIsReadAsWritten(t *testing.T) {
	sepolia := constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	for written, refused := range map[string]string{
		"1":    "",
		"1000": "",
		// A base-0 parser reads 012 as 10.
		"012":  `EVM_CANONICAL_CONFIRMATIONS is not a plain decimal number`,
		"0":    "EVM_CANONICAL_CONFIRMATIONS is outside 1..1000",
		"1001": "EVM_CANONICAL_CONFIRMATIONS is outside 1..1000",
	} {
		t.Run(written, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			chain := loadEVMChain(t, db, evmCompositionNodeFor(t, evmSepoliaChainID), map[string]string{
				"EVM_CANONICAL_CONFIRMATIONS": written, "EVM_CANONICAL_TERMINAL_VERIFIER": "node_state",
				"ETHERSCAN_API_KEY": "",
			}, config.ModeTestnet)
			t.Cleanup(func() { _ = chain.Close() })
			err := chain.Provision(context.Background())
			depth, seeded := storedConfirmationDepth(t, db, sepolia)
			switch {
			case refused == "" && (err != nil || strconv.FormatInt(depth, 10) != written):
				t.Fatalf("Provision = %v with policy %d (seeded %v), want Sepolia at %s", err, depth, seeded, written)
			case refused != "" && (err == nil || !strings.Contains(err.Error(), refused) || seeded ||
				!strings.Contains(err.Error(), "recreate the api with the new environment") ||
				strings.Contains(err.Error(), "="+written)):
				t.Fatalf("Provision = %v with policy %d (seeded %v), want a refusal saying %q and nothing seeded",
					err, depth, seeded, refused)
			}
		})
	}
}

// Mainnet seeds no dynamic network (an operator's SQL step) and no unapproved built-in; testnet seeds all.
func TestMainnetNeverSeedsADynamicEVMNetwork(t *testing.T) {
	chain := &evmChain{
		cfg:             evmConfig{Mode: config.ModeMainnet, CanonicalConfirmations: "12", EthereumConfirmationsApproved: "64"},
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
	seeds, err := chain.canonicalSeedNetworks()
	if err != nil || len(seeds) != 1 || seeds[0].ChainID != 1 || seeds[0].RequiredConfirmations != 64 {
		t.Fatalf("mainnet seeds %+v (%v), want Ethereum alone at its approved 64", seeds, err)
	}
	chain.cfg.Mode = config.ModeTestnet
	seeds, err = chain.canonicalSeedNetworks()
	if err != nil || len(seeds) != 3 || slices.ContainsFunc(seeds, func(seed evmprovisioning.Network) bool {
		return seed.RequiredConfirmations != 12
	}) {
		t.Fatalf("testnet seeds %+v (%v), want every network at EVM_CANONICAL_CONFIRMATIONS", seeds, err)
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

// The changed-depth WARNs in a JSON process log.
func confirmationPolicyWarnings(log string) []map[string]any {
	var warnings []map[string]any
	for _, line := range strings.Split(log, "\n") {
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) == nil && entry["level"] == "WARN" &&
			strings.Contains(fmt.Sprint(entry["msg"]), "confirmation policy") {
			warnings = append(warnings, entry)
		}
	}
	return warnings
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
