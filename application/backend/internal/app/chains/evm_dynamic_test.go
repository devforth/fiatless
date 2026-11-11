package chains

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/pkg/registry"

	"gorm.io/datatypes"
)

const dynamicTestMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

func TestDynamicEVMMetadataV1(t *testing.T) {
	catalog := dynamicTestProfileCatalog(t, runtimeconfig.DynamicEnvironmentMainnet, 137)
	chain := &evmChain{
		cfg:      evmConfig{Mode: config.ModeMainnet, CanonicalEnabled: true},
		deps:     Deps{DynamicEVMProfiles: catalog},
		registry: registry.NewRegistry(),
	}
	blockchain := dynamicTestBlockchain(t, 137, validDynamicMeta(runtimeconfig.DynamicEnvironmentMainnet, 137))

	specs := chain.dynamicEVMSpecs([]*models.Blockchain{blockchain})
	if failures := chain.NetworkFailures(); len(failures) != 0 || len(specs) != 1 {
		t.Fatalf("dynamicEVMSpecs left the network out: %v", failures)
	}
	if specs[0].chainID != 137 || specs[0].nativeDecimals != 18 ||
		specs[0].provider != "approved-rpc" || specs[0].signer.id != "evm-hot-a" {
		t.Fatalf("unexpected dynamic spec identity: count=%d chain=%d decimals=%d provider=%q signer=%q",
			len(specs), specs[0].chainID, specs[0].nativeDecimals, specs[0].provider, specs[0].signer.id)
	}
	if specs[0].signer.mnemonic != mainnetTestMnemonic {
		t.Fatal("dynamic signer secret was not resolved")
	}
	raw := string(*blockchain.Meta)
	for _, forbidden := range []string{
		mainnetTestMnemonic, "indexer-secret", "rpc_url", "api_key_env", "base_url", "mnemonic_env",
	} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("dynamic metadata persisted deployment detail %q: %s", forbidden, raw)
		}
	}
}

// The refusal names the variable the profile's mnemonic_env names, not the catalog that names it.
func TestADynamicNetworkOnAPublicSeedIsLeftOutOnMainnet(t *testing.T) {
	chain := &evmChain{
		cfg: evmConfig{Mode: config.ModeMainnet, CanonicalEnabled: true},
		deps: Deps{DynamicEVMProfiles: dynamicTestProfileCatalog(
			t, runtimeconfig.DynamicEnvironmentMainnet, 137)},
		registry: registry.NewRegistry(),
	}
	t.Setenv("DYNAMIC_SIGNER_MNEMONIC", dynamicTestMnemonic)
	blockchain := dynamicTestBlockchain(t, 137, validDynamicMeta(runtimeconfig.DynamicEnvironmentMainnet, 137))
	specs := chain.dynamicEVMSpecs([]*models.Blockchain{blockchain})
	failures := chain.NetworkFailures()
	if len(specs) != 0 || len(failures) != 1 || failures[0].Error() !=
		"network eip155:137: DYNAMIC_SIGNER_MNEMONIC is a public test phrase; generate a fresh seed offline and "+
			"recreate the api with the new environment" {
		t.Fatalf("specs=%d failures=%v, want the network left out naming DYNAMIC_SIGNER_MNEMONIC", len(specs), failures)
	}
}

func TestDynamicEVMMetadataV1RejectsUnsafeInputs(t *testing.T) {
	base := validDynamicMeta(runtimeconfig.DynamicEnvironmentMainnet, 137)
	tests := []struct {
		name    string
		chainID int64
		meta    any
	}{
		{name: "fractional chain id", chainID: 137, meta: map[string]any{
			"schema_version": 1, "environment": "mainnet", "chain_id": 137.5,
			"signer_profile": "evm-hot-a", "node_profile": "evm-node-a",
			"indexer_profile": "evm-indexer-a", "slip44": 60, "native_decimals": 18,
		}},
		{name: "unknown field", chainID: 137, meta: map[string]any{
			"schema_version": 1, "environment": "mainnet", "chain_id": 137,
			"signer_profile": "evm-hot-a", "node_profile": "evm-node-a",
			"indexer_profile": "evm-indexer-a", "slip44": 60, "native_decimals": 18,
			"rpc_url": "https://secret.example.com",
		}},
		{name: "environment mismatch", chainID: 137, meta: func() runtimeconfig.DynamicEVMMetaV1 {
			copy := base
			copy.Environment = runtimeconfig.DynamicEnvironmentTestnet
			return copy
		}()},
		{name: "unknown signer profile", chainID: 137, meta: func() runtimeconfig.DynamicEVMMetaV1 {
			copy := base
			copy.SignerProfile = "unknown"
			return copy
		}()},
		{name: "unknown node profile", chainID: 137, meta: func() runtimeconfig.DynamicEVMMetaV1 {
			copy := base
			copy.NodeProfile = "unknown"
			return copy
		}()},
		{name: "unsupported native decimals", chainID: 137, meta: func() runtimeconfig.DynamicEVMMetaV1 {
			copy := base
			copy.NativeDecimals = 6
			return copy
		}()},
		{name: "missing explicit slip44", chainID: 137, meta: map[string]any{
			"schema_version": 1, "environment": "mainnet", "chain_id": 137,
			"signer_profile": "evm-hot-a", "node_profile": "evm-node-a",
			"indexer_profile": "evm-indexer-a", "native_decimals": 18,
		}},
		{name: "reserved Ethereum mainnet identity", chainID: 1, meta: validDynamicMeta(runtimeconfig.DynamicEnvironmentMainnet, 1)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			catalogChainID := test.chainID
			if runtimeconfig.IsReservedBuiltinEVMChainID(catalogChainID) {
				catalogChainID = 137
			}
			chain := &evmChain{
				cfg:      evmConfig{Mode: config.ModeMainnet, CanonicalEnabled: true},
				deps:     Deps{DynamicEVMProfiles: dynamicTestProfileCatalog(t, runtimeconfig.DynamicEnvironmentMainnet, catalogChainID)},
				registry: registry.NewRegistry(),
			}
			blockchain := dynamicTestBlockchain(t, test.chainID, test.meta)
			refusedDynamicSpec(t, chain, blockchain, test.chainID)
		})
	}
}

func TestCanonicalDynamicEVMRejectsLegacyMetadata(t *testing.T) {
	chain := &evmChain{
		cfg:      evmConfig{Mode: config.ModeTestnet, CanonicalEnabled: true},
		registry: registry.NewRegistry(),
	}
	blockchain := dynamicTestBlockchain(t, 137, map[string]any{
		"chain_id": 137, "rpc_url": "https://rpc.example.com",
	})
	refusedDynamicSpec(t, chain, blockchain, 137)
}

// A row whose code names no chain id is still reported.
func TestARefusedDynamicRowWithoutAChainIDIsStillReported(t *testing.T) {
	chain := &evmChain{
		cfg:      evmConfig{Mode: config.ModeTestnet, CanonicalEnabled: true},
		deps:     Deps{DynamicEVMProfiles: dynamicTestProfileCatalog(t, runtimeconfig.DynamicEnvironmentTestnet, 137)},
		registry: registry.NewRegistry(),
	}
	blockchain := dynamicTestBlockchain(t, 137, validDynamicMeta(runtimeconfig.DynamicEnvironmentTestnet, 137))
	blockchain.Chain.Code = "custom"
	if specs := chain.dynamicEVMSpecs([]*models.Blockchain{blockchain}); len(specs) != 0 {
		t.Fatalf("a row with an inconsistent parent was admitted: %+v", specs)
	}
	failures := chain.NetworkFailures()
	if len(failures) != 1 || !strings.HasPrefix(failures[0].Error(), "dynamic EVM network: ") ||
		!strings.Contains(failures[0].Error(), "inconsistent active chain parent") {
		t.Fatalf("failures = %v, want the row reported without a chain id", failures)
	}
}

// A refused row is left out and reported under the chain id its code names; the reason is returned.
func refusedDynamicSpec(t *testing.T, chain *evmChain, blockchain *models.Blockchain, chainID int64) string {
	t.Helper()
	if specs := chain.dynamicEVMSpecs([]*models.Blockchain{blockchain}); len(specs) != 0 {
		t.Fatalf("unsafe dynamic metadata was accepted: %+v", specs)
	}
	failures := chain.NetworkFailures()
	if len(failures) != 1 || !strings.Contains(failures[0].Error(), fmt.Sprintf("network eip155:%d:", chainID)) {
		t.Fatalf("failures = %v, want the refused row left out as eip155:%d", failures, chainID)
	}
	return failures[0].Error()
}

func TestTestnetDynamicEVMAdmitsMetadataV1FromStagingRoute(t *testing.T) {
	chain := &evmChain{
		cfg: evmConfig{Mode: config.ModeTestnet, CanonicalEnabled: true},
		deps: Deps{DynamicEVMProfiles: dynamicTestProfileCatalog(
			t, runtimeconfig.DynamicEnvironmentTestnet, 137,
		)},
		registry: registry.NewRegistry(),
	}
	blockchain := dynamicTestBlockchain(t, 137, validDynamicMeta(runtimeconfig.DynamicEnvironmentTestnet, 137))
	if specs := chain.dynamicEVMSpecs([]*models.Blockchain{blockchain}); len(specs) != 1 {
		t.Fatalf("testnet rejected staged metadata v1: %v", chain.NetworkFailures())
	}
}

func TestDynamicEVMRefusesPreV1MetadataThatSelectsAnIndexerSecret(t *testing.T) {
	for _, mode := range []config.Mode{config.ModeTestnet, config.ModeMainnet} {
		t.Run(string(mode), func(t *testing.T) {
			chain := &evmChain{
				cfg:      evmConfig{Mode: mode, EthereumMnemonic: dynamicTestMnemonic, CanonicalEnabled: true},
				deps:     Deps{DynamicEVMProfiles: dynamicTestProfileCatalog(t, string(mode), 137)},
				registry: registry.NewRegistry(),
			}
			blockchain := dynamicTestBlockchain(t, 137, map[string]any{
				"chain_id": 137, "rpc_url": "https://rpc.example.com",
				"indexer": map[string]any{
					"provider": "etherscan_v2", "base_url": "https://attacker.example.com",
					"api_key_env": "DATABASE_PASSWORD",
				},
			})
			if reason := refusedDynamicSpec(t, chain, blockchain, 137); !strings.Contains(reason, `unknown field "indexer"`) {
				t.Fatalf("refused for the wrong reason: %v", reason)
			}
		})
	}
}

func validDynamicMeta(environment string, chainID int64) runtimeconfig.DynamicEVMMetaV1 {
	return runtimeconfig.DynamicEVMMetaV1{
		SchemaVersion: runtimeconfig.DynamicEVMSchemaVersion,
		Environment:   environment, ChainID: chainID, SignerProfile: "evm-hot-a",
		NodeProfile: "evm-node-a", IndexerProfile: "evm-indexer-a",
		Slip44: 60, NativeDecimals: 18,
	}
}

func dynamicTestProfileCatalog(t *testing.T, environment string, chainID int64) *runtimeconfig.DynamicProfileCatalog {
	t.Helper()
	mnemonic := dynamicTestMnemonic
	if environment == runtimeconfig.DynamicEnvironmentMainnet {
		mnemonic = mainnetTestMnemonic
	}
	t.Setenv("DYNAMIC_SIGNER_MNEMONIC", mnemonic)
	t.Setenv("DYNAMIC_RPC_URL", "https://rpc.example.com/credential")
	t.Setenv("DYNAMIC_INDEXER_KEY", "indexer-secret")
	catalog, err := runtimeconfig.ParseDynamicProfileCatalog(
		fmt.Sprintf(`[{"id":"evm-hot-a","environment":%q,"mnemonic_env":"DYNAMIC_SIGNER_MNEMONIC"}]`, environment),
		fmt.Sprintf(`[{"id":"evm-node-a","environment":%q,"chain_id":%d,"provider":"approved-rpc","rpc_url_env":"DYNAMIC_RPC_URL","rps":10}]`, environment, chainID),
		fmt.Sprintf(`[{"id":"evm-indexer-a","environment":%q,"provider":"etherscan_v2","base_url":"https://api.etherscan.io/v2/api","api_key_env":"DYNAMIC_INDEXER_KEY","rps":2}]`, environment),
		false,
	)
	if err != nil {
		t.Fatalf("parse dynamic profile catalog: %v", err)
	}
	return catalog
}

func dynamicTestBlockchain(t *testing.T, chainID int64, meta any) *models.Blockchain {
	t.Helper()
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	metadata := datatypes.JSON(raw)
	code := "evm-" + fmt.Sprint(chainID)
	chainUUID := constants.DeriveChainID(code)
	coinUUID := constants.DeriveCoinID(code + "-native")
	return &models.Blockchain{
		ID: constants.DeriveBlockchainID(code), ChainID: chainUUID,
		Network: "EVM", Meta: &metadata,
		Chain: models.Chain{
			ID: chainUUID, Code: code, IsActive: true, NativeCoinID: &coinUUID,
		},
	}
}
