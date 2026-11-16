package chains

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Deliberately not a built-in chain id: this network exists only as a blockchains row.
const dynamicProvisionChainID int64 = 80002

const dynamicProvisionSlip44 int64 = 60

func TestADynamicEVMNetworkComposesThroughRealProvision(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	nodeURL := evmCompositionNodeFor(t, dynamicProvisionChainID)
	indexerURL := evmCompositionIndexer(t)

	blockchainID := seedDynamicMetaNetwork(t, db, dynamicProvisionChainID)

	t.Setenv("DYNAMIC_PROVISION_MNEMONIC", dynamicTestMnemonic)
	t.Setenv("DYNAMIC_PROVISION_RPC_URL", nodeURL)
	t.Setenv("DYNAMIC_PROVISION_INDEXER_KEY", "dynamic-provision-test-key")

	catalog := dynamicProvisionCatalog(t, indexerURL)

	chain := &evmChain{}
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: chain.Config(),
		Lookuper: envconfig.MapLookuper(map[string]string{
			"EVM_CANONICAL_ENABLED":           "true",
			"EVM_CANONICAL_TERMINAL_VERIFIER": "provider_boundary_block",
			// No ETHEREUM_* or BSC_* mnemonic: a dynamic-only deployment.
		}),
	}); err != nil {
		t.Fatalf("process EVM configuration: %v", err)
	}

	enabled, err := chain.Init(Deps{
		Context: context.Background(), Mode: config.ModeTestnet,
		DB: db, Repos: repositories.NewRepositories(db),
		DynamicEVMProfiles:         catalog,
		DynamicEVMAdmissionTimeout: 10 * time.Second,
		DynamicEVMMaxNetworks:      8,
		DynamicEVMAllowPrivateRPC:  true,
	})
	if err != nil || !enabled {
		t.Fatalf("initialize the EVM chain with only a dynamic network: "+
			"enabled=%v err=%v", enabled, err)
	}
	if len(chain.dynamicRuntime) != 1 {
		t.Fatalf("addDynamic produced %d dynamic runtimes, want 1: the network was "+
			"never admitted from blockchains.meta", len(chain.dynamicRuntime))
	}

	if err := chain.Provision(context.Background()); err != nil {
		t.Fatalf("provision a dynamic EVM network: %v", err)
	}

	var identity models.ChainRuntimeIdentity
	if err := db.First(&identity, "blockchain_id = ?", blockchainID).Error; err != nil {
		t.Fatalf("the dynamic network was never provisioned: %v", err)
	}
	if identity.Namespace != "eip155" ||
		identity.Reference != strconv.FormatInt(dynamicProvisionChainID, 10) {
		t.Fatalf("dynamic identity = %s:%s, want eip155:%d",
			identity.Namespace, identity.Reference, dynamicProvisionChainID)
	}

	var bindings int64
	if err := db.Raw(
		`SELECT count(*) FROM chain_signer_bindings WHERE blockchain_id = ?`,
		blockchainID).Scan(&bindings).Error; err != nil {
		t.Fatalf("count signer bindings: %v", err)
	}
	if bindings != 1 {
		t.Fatalf("dynamic network carries %d signer bindings, want 1", bindings)
	}

	var binding struct {
		SignerProfile      string `gorm:"column:signer_profile"`
		DerivationScheme   string `gorm:"column:derivation_scheme"`
		CoinType           int64  `gorm:"column:coin_type"`
		MainAddress        string `gorm:"column:main_address"`
		MainDerivationPath string `gorm:"column:main_derivation_path"`
	}
	if err := db.Raw(`
		SELECT signer_profile, derivation_scheme, coin_type, main_address,
		       main_derivation_path
		  FROM chain_signer_bindings WHERE blockchain_id = ?
	`, blockchainID).Scan(&binding).Error; err != nil {
		t.Fatalf("read the admitted signer binding: %v", err)
	}
	if binding.SignerProfile != "dynamic-provision-signer" {
		t.Fatalf("signer profile = %q, want the catalog profile the meta named",
			binding.SignerProfile)
	}
	if binding.DerivationScheme != "bip44" || binding.CoinType != dynamicProvisionSlip44 {
		t.Fatalf("derivation = %s/coin %d, want bip44/%d: the coin type comes from the "+
			"network's own DynamicEVMMetaV1.Slip44 and is what every later derivation "+
			"uses", binding.DerivationScheme, binding.CoinType, dynamicProvisionSlip44)
	}
	if binding.MainDerivationPath != "m/44'/60'/0'/0/0" {
		t.Fatalf("derivation path = %q, want m/44'/60'/0'/0/0", binding.MainDerivationPath)
	}
	// The BIP-39 "abandon ... about" vector's m/44'/60'/0'/0/0 address: proves the configured mnemonic and coin type.
	if binding.MainAddress != "0x9858EfFD232B4033E47d90003D41EC34EcaEda94" {
		t.Fatalf("main address = %q, want the test vector's m/44'/60'/0'/0/0 address; "+
			"the custody identity recorded for this network is not the one the "+
			"configured signer profile derives", binding.MainAddress)
	}

	published := 0
	for _, capability := range chain.PublicAssetCapabilities() {
		if capability.NetworkID == blockchainID {
			published++
		}
	}
	if published != 2 {
		t.Fatalf("the dynamic network published %d capabilities, want 2 (native "+
			"and ERC-20)", published)
	}
	if err := chain.ValidateTasks(chain.Tasks()); err != nil {
		t.Fatalf("the dynamic-only schedule failed its own coverage check: %v", err)
	}
}

func seedDynamicMetaNetwork(
	t *testing.T, db *gorm.DB, chainID int64,
) uuid.UUID {
	t.Helper()
	return seedDynamicMetaNetworkOn(t, db, chainID, "dynamic-provision-node")
}

func seedDynamicMetaNetworkOn(
	t *testing.T, db *gorm.DB, chainID int64, nodeProfile string,
) uuid.UUID {
	t.Helper()
	meta, err := json.Marshal(runtimeconfig.DynamicEVMMetaV1{
		SchemaVersion: 1, Environment: "testnet", ChainID: chainID,
		SignerProfile: "dynamic-provision-signer",
		NodeProfile:   nodeProfile,
		// Required: the global ETHERSCAN_* settings cover built-ins only.
		IndexerProfile: "dynamic-provision-indexer",
		Slip44:         uint32(dynamicProvisionSlip44), NativeDecimals: 18,
	})
	if err != nil {
		t.Fatalf("encode dynamic meta: %v", err)
	}
	blockchainID := seedDynamicBindingNetwork(t, db, chainID)
	// Provision cross-checks metadata, legacy token and canonical asset decimals, so all three must say 18.
	var coinID uuid.UUID
	if err := db.Raw(
		`SELECT native_coin_id FROM chains WHERE id = (
		     SELECT chain_id FROM blockchains WHERE id = ?)`, blockchainID,
	).Row().Scan(&coinID); err != nil {
		t.Fatalf("read the network's native coin: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Token{
		ID: constants.DeriveTokenID(blockchainID, ""), CoinID: coinID,
		Type: models.TokenTypeNative, Name: "Dynamic native", Symbol: "DYN",
		Decimals: 18, BlockchainID: blockchainID,
	}).Error; err != nil {
		t.Fatalf("seed the legacy native token: %v", err)
	}
	encoded := datatypes.JSON(meta)
	if err := db.Model(&models.Blockchain{}).Where("id = ?", blockchainID).
		Update("meta", &encoded).Error; err != nil {
		t.Fatalf("attach dynamic meta: %v", err)
	}
	return blockchainID
}

func dynamicProvisionCatalog(
	t *testing.T, indexerURL string,
) *runtimeconfig.DynamicProfileCatalog {
	t.Helper()
	profiles := dynamicProvisionProfiles(t, indexerURL)
	catalog, err := runtimeconfig.ParseDynamicProfileCatalog(profiles.SignerProfilesJSON, profiles.NodeProfilesJSON,
		profiles.IndexerProfilesJSON, profiles.AllowPrivateRPC)
	if err != nil {
		t.Fatalf("parse the dynamic profile catalog: %v", err)
	}
	return catalog
}

// The settings the catalog is read from, as a process reads them.
func dynamicProvisionProfiles(t *testing.T, indexerURL string) config.DynamicEVMConfig {
	t.Helper()
	signers, err := json.Marshal([]runtimeconfig.DynamicSignerProfileConfig{{
		ID: "dynamic-provision-signer", Environment: "testnet",
		MnemonicEnv: "DYNAMIC_PROVISION_MNEMONIC",
	}})
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := json.Marshal([]runtimeconfig.DynamicNodeProfileConfig{{
		ID: "dynamic-provision-node", Environment: "testnet",
		ChainID: dynamicProvisionChainID, Provider: "approved-rpc",
		RPCURLEnv: "DYNAMIC_PROVISION_RPC_URL", RPS: 50,
	}})
	if err != nil {
		t.Fatal(err)
	}
	indexers, err := json.Marshal([]runtimeconfig.DynamicIndexerProfileConfig{{
		ID: "dynamic-provision-indexer", Environment: "testnet",
		Provider: "etherscan_v2", BaseURL: indexerURL,
		APIKeyEnv: "DYNAMIC_PROVISION_INDEXER_KEY", RPS: 2,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return config.DynamicEVMConfig{SignerProfilesJSON: string(signers), NodeProfilesJSON: string(nodes),
		IndexerProfilesJSON: string(indexers), AllowPrivateRPC: true}
}
