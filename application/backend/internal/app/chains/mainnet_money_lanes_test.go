package chains

import (
	"context"
	"encoding/hex"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	bip39 "github.com/tyler-smith/go-bip39"
	"gorm.io/gorm"

	evmprovisioning "fiatless/internal/chainsync/evm/provisioning"
	tronruntime "fiatless/internal/chainsync/tron/runtime"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// From fixed entropy, so it is on no public list: mainnet refuses every published test phrase.
var mainnetTestMnemonic = func() string {
	entropy, _ := hex.DecodeString("97525d6fffc11dd451a0bc0f49c0a214")
	phrase, err := bip39.NewMnemonic(entropy)
	if err != nil {
		panic(err)
	}
	return phrase
}()

// The pilot's payout and sweep lanes compose on mainnet, against nodes that answer mainnet identities.
func TestMainnetComposesThePilotMoneyLanes(t *testing.T) {
	t.Parallel()
	t.Run("ethereum and bsc", func(t *testing.T) {
		owner := testutil.NewPostgresDB(t)
		seedBuiltinBindingNetworks(t, owner)
		ethereum := constants.GetEthereumBlockchainID(models.EthereumMainnet)
		bsc := constants.GetBSCBlockchainID(models.BSCMainnet)
		chainIDs := map[uuid.UUID]int64{ethereum: 1, bsc: 56}
		auditMainnetEVM(t, owner, chainIDs)
		for networkID := range chainIDs {
			enterEVMNativeSweepPolicy(t, owner, networkID)
		}

		chain := loadEVMChain(t, runtimeRoleDB(t, owner), evmCompositionNodeFor(t, 1), map[string]string{
			"BSC_WALLET_MNEMONIC":             mainnetTestMnemonic,
			"BSC_NODE_URL":                    evmCompositionNodeFor(t, 56),
			"BSC_RPS":                         "50",
			"EVM_CANONICAL_TERMINAL_VERIFIER": "node_state",
			"ETHERSCAN_API_KEY":               "",
			"EVM_OUTBOUND_ENABLED":            "true",
			"EVM_OUTBOUND_POLICIES_JSON": "[" + validEVMOutboundPolicyJSON(1) + "," +
				validEVMOutboundPolicyJSON(56) + "]",
			"EVM_SWEEP_ENABLED": "true",

			"ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED": "64",
			"BSC_CANONICAL_CONFIRMATIONS_APPROVED":      "12",
		}, config.ModeMainnet)
		if err := chain.Provision(context.Background()); err != nil {
			t.Fatalf("mainnet Ethereum and BSC refused their money lanes: %v", err)
		}
		if failures := chain.NetworkFailures(); len(failures) != 0 {
			t.Fatalf("mainnet left a network out: %v", failures)
		}
		for networkID := range chainIDs {
			if _, sweeping := chain.sweepNetworkIDs[networkID]; !sweeping {
				t.Fatalf("the mainnet sweep lane skipped network %s", networkID)
			}
		}
		requireMainnetMoneyLanes(t, owner, chain, "0x742d35Cc6634C0532925a3b844Bc454e4438f44e", ethereum, bsc)
	})

	// A treasury the operator funds by hand pays out without a sweep lane, as on testnet.
	t.Run("ethereum payouts without sweeping", func(t *testing.T) {
		owner := testutil.NewPostgresDB(t)
		seedBuiltinBindingNetworks(t, owner)
		ethereum := constants.GetEthereumBlockchainID(models.EthereumMainnet)
		auditMainnetEVM(t, owner, map[uuid.UUID]int64{ethereum: 1})
		chain := loadEVMChain(t, runtimeRoleDB(t, owner), evmCompositionNodeFor(t, 1), map[string]string{
			"EVM_CANONICAL_TERMINAL_VERIFIER": "node_state",
			"ETHERSCAN_API_KEY":               "",
			"EVM_OUTBOUND_ENABLED":            "true",
			"EVM_OUTBOUND_POLICIES_JSON":      "[" + validEVMOutboundPolicyJSON(1) + "]",
			// On when unset (config.ReadSettings): turned off by hand.
			"EVM_SWEEP_ENABLED": "false",

			"ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED": "64",
		}, config.ModeMainnet)
		if err := chain.Provision(context.Background()); err != nil {
			t.Fatalf("mainnet Ethereum refused payouts without a sweep lane: %v", err)
		}
		if chain.withdrawalWorker == nil || chain.sweepWorker != nil {
			t.Fatalf("composed payouts=%v sweeping=%v, want payouts alone",
				chain.withdrawalWorker != nil, chain.sweepWorker != nil)
		}
	})

	t.Run("tron", func(t *testing.T) {
		owner := testutil.NewPostgresDB(t)
		seedBuiltinBindingNetworks(t, owner)
		db := runtimeRoleDB(t, owner)
		networkID := constants.GetTronBlockchainID(models.TronMainnet)
		node := startTronCompositionNode(t, tronruntime.MainnetReference)
		environment := map[string]string{
			"TRON_CANONICAL_CONFIRMATIONS_APPROVED": "25",
			"TRON_SOLIDITY_NODE_ADDRESS":            node,
			"TRONSCAN_BASE_URL":                     "http://127.0.0.1:1",
			"TRON_OUTBOUND_ENABLED":                 "true",
			"TRON_SWEEP_ENABLED":                    "true",
		}
		first := loadTronChain(t, db, node, environment, config.ModeMainnet)
		seedSignerBinding(t, owner, networkID, first)
		if err := first.Provision(context.Background()); err != nil {
			t.Fatalf("mainnet Tron refused its money lanes: %v", err)
		}
		// A policy applies at the next start, so the operator sets it and the process restarts.
		enterEVMNativeSweepPolicy(t, owner, networkID)
		chain := loadTronChain(t, db, node, environment, config.ModeMainnet)
		if err := chain.Provision(context.Background()); err != nil {
			t.Fatalf("mainnet Tron refused its money lanes after a restart: %v", err)
		}
		requireMainnetMoneyLanes(t, owner, chain, "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", networkID)
	})
}

// The binding and canonical rows a first start writes, staged as a reviewed install writes them.
func auditMainnetEVM(t *testing.T, owner *gorm.DB, chainIDs map[uuid.UUID]int64) {
	t.Helper()
	profiles := map[int64]string{1: ethereumEnvSignerProfile, 56: bscEnvSignerProfile}
	var audited []evmprovisioning.Network
	for networkID, chainID := range chainIDs {
		address, path := deriveBuiltinBindingIdentity(t, networkID, "")
		seedBuiltinEVMSignerBinding(t, owner, networkID, profiles[chainID], address, path)
		audited = append(audited, evmprovisioning.Network{
			BlockchainID: networkID, ChainID: chainID, NativeDecimals: 18, RequiredConfirmations: 12,
		})
	}
	if err := evmprovisioning.SeedEVMCanonical(
		context.Background(), owner, audited, "mainnet-money-lanes"); err != nil {
		t.Fatalf("perform the audited mainnet canonical EVM provisioning step: %v", err)
	}
}

// Read through the merchant API store, and every money-lane task runs a first tick.
func requireMainnetMoneyLanes(
	t *testing.T, owner *gorm.DB, chain Chain, destination string, networks ...uuid.UUID,
) {
	t.Helper()
	scheduled := chain.(TaskProvider).Tasks()
	if err := chain.(TaskSetValidator).ValidateTasks(scheduled); err != nil {
		t.Fatalf("the mainnet schedule failed its own coverage check: %v", err)
	}
	var names []string
	for _, task := range scheduled {
		names = append(names, task.Name)
	}
	requireTask(t, names, "withdrawal-broadcast")
	requireTask(t, names, "sweep")
	for _, task := range scheduled {
		if !strings.Contains(task.Name, "withdrawal") && !strings.Contains(task.Name, "sweep") {
			continue
		}
		if err := task.Do(context.Background()); err != nil {
			t.Fatalf("mainnet task %s failed its first tick: %v", task.Name, err)
		}
	}

	advertised := map[uuid.UUID]bool{}
	for _, capability := range chain.(PublicAssetCapabilityProvider).PublicAssetCapabilities() {
		if capability.Standard == models.AssetStandardNative {
			advertised[capability.NetworkID] = capability.WithdrawalEnabled && capability.SweepEnabled &&
				slices.Contains(capability.SweepAssetKeys(), "native")
		}
	}
	for _, networkID := range networks {
		if !advertised[networkID] {
			t.Fatalf("mainnet network %s does not advertise payouts and native sweeping", networkID)
		}
	}

	store := publicAPIStore(t, owner, true, []Chain{chain})
	for _, networkID := range networks {
		label := admissionChain{name: "mainnet-" + networkID.String()}
		if err := admitWithdrawal(t, store, label, nativeAssetID(networkID), destination, "pilot"); err != nil {
			t.Fatalf("mainnet refused a payout on %s: %v", networkID, err)
		}
	}
}
