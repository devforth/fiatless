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

// dynamicProvisionChainID is the EIP-155 chain this dynamic network serves. It
// is deliberately not a built-in one: the whole point is a network that exists
// only because the operator put a row in `blockchains`.
const dynamicProvisionChainID int64 = 80002

// dynamicProvisionSlip44 is the coin type this network's meta declares. It is the
// value the signer binding must record and every later derivation must use.
const dynamicProvisionSlip44 int64 = 60

// TestADynamicEVMNetworkComposesThroughRealProvision closes the last
// "reaches zero real Provision" gap in R0.
//
// One evmChain composes built-in networks from environment variables and dynamic
// ones from `blockchains.meta` through a completely different admission path:
// addDynamic loads the active EVM rows, decodes each row's DynamicEVMMetaV1,
// resolves its signer / node / indexer profiles out of the catalog, dials a
// restricted client per network, and admits an immutable signer binding. Every
// dynamic test before this one injected the finished dynamicRuntime map into the
// struct, so none of that path ran — and the goal document forbids exactly that
// substitution: "assigning chain fields ... does not prove reachability".
//
// The consequence of it being untested is not subtle. A deployment whose only
// networks are dynamic — which is the entire point of the feature — would have
// had no test covering how those networks come to exist.
func TestADynamicEVMNetworkComposesThroughRealProvision(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	nodeURL := evmCompositionNodeFor(t, dynamicProvisionChainID)
	indexerURL := evmCompositionIndexer(t)

	blockchainID := seedDynamicMetaNetwork(t, db, dynamicProvisionChainID)

	// Secrets are referenced by ENV VAR NAME in the catalog and resolved at
	// admission, never stored in the catalog itself. Setting them here is what a
	// deployment does.
	t.Setenv("DYNAMIC_PROVISION_MNEMONIC", dynamicTestMnemonic)
	t.Setenv("DYNAMIC_PROVISION_RPC_URL", nodeURL)
	t.Setenv("DYNAMIC_PROVISION_INDEXER_KEY", "dynamic-provision-test-key")

	catalog := dynamicProvisionCatalog(t, indexerURL)

	chain := &evmChain{}
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: chain.Config(),
		Lookuper: envconfig.MapLookuper(map[string]string{
			"EVM_CANONICAL_ENABLED": "true",
			// The only shipped terminal verifier, and an explicit opt-in.
			"EVM_CANONICAL_TERMINAL_VERIFIER": "provider_boundary_block",
			// No built-in network is configured: no ETHEREUM_* or BSC_* mnemonic.
			// A deployment running only dynamic networks is the case this covers.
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
	// Init is where addDynamic runs. If the admission path did not produce a
	// runtime, everything below would be testing an empty chain.
	if len(chain.dynamicRuntime) != 1 {
		t.Fatalf("addDynamic produced %d dynamic runtimes, want 1: the network was "+
			"never admitted from blockchains.meta", len(chain.dynamicRuntime))
	}

	if err := chain.Provision(context.Background()); err != nil {
		t.Fatalf("provision a dynamic EVM network: %v", err)
	}

	// The immutable CAIP-2 identity, which NewBundle reads before anything else.
	var identity models.ChainRuntimeIdentity
	if err := db.First(&identity, "blockchain_id = ?", blockchainID).Error; err != nil {
		t.Fatalf("the dynamic network was never provisioned: %v", err)
	}
	if identity.Namespace != "eip155" ||
		identity.Reference != strconv.FormatInt(dynamicProvisionChainID, 10) {
		t.Fatalf("dynamic identity = %s:%s, want eip155:%d",
			identity.Namespace, identity.Reference, dynamicProvisionChainID)
	}

	// The signer binding admission writes, which is what records WHERE this
	// network's money is and is immutable once written.
	var bindings int64
	if err := db.Raw(
		`SELECT count(*) FROM chain_signer_bindings WHERE blockchain_id = ?`,
		blockchainID).Scan(&bindings).Error; err != nil {
		t.Fatalf("count signer bindings: %v", err)
	}
	if bindings != 1 {
		t.Fatalf("dynamic network carries %d signer bindings, want 1", bindings)
	}

	// R4 item 3: the binding must PRESERVE the configured custody identity and the
	// SLIP-44 coin type, not merely exist. Every column below is what a later
	// component reads to decide where this network's money is, and admission
	// refuses a start whose binding disagrees with any of them — "signer binding
	// differs from configured custody identity" — so a binding that recorded the
	// wrong one would wedge the network on the next
	// boot rather than at admission, on a row nothing else can rewrite.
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
	// The identity half, and the reason this is a hardcoded address rather than a
	// non-empty check. dynamicTestMnemonic is the published BIP-39 test vector
	// "abandon ... about", whose address at m/44'/60'/0'/0/0 is this one. So the
	// assertion proves the address was derived from the CONFIGURED mnemonic at the
	// CONFIGURED coin type — an address derived from anything else, or at another
	// index or coin type, is a different string. Nothing here fabricates a
	// credential: the mnemonic reaches the runtime through the env var NAME the
	// catalog holds, which is the production mechanism.
	if binding.MainAddress != "0x9858EfFD232B4033E47d90003D41EC34EcaEda94" {
		t.Fatalf("main address = %q, want the test vector's m/44'/60'/0'/0/0 address; "+
			"the custody identity recorded for this network is not the one the "+
			"configured signer profile derives", binding.MainAddress)
	}

	// And it reaches a merchant: a provisioned network no capability names is not
	// composed, whatever the identity row says.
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

// seedDynamicMetaNetwork writes the row an operator adds to make a network
// exist: an active EVM blockchain whose meta selects the profiles by id.
func seedDynamicMetaNetwork(
	t *testing.T, db *gorm.DB, chainID int64,
) uuid.UUID {
	t.Helper()
	meta, err := json.Marshal(runtimeconfig.DynamicEVMMetaV1{
		SchemaVersion: 1, Environment: "testnet", ChainID: chainID,
		SignerProfile: "dynamic-provision-signer",
		NodeProfile:   "dynamic-provision-node",
		// Canonical history refuses to start without an indexer for candidate
		// hashes, and a dynamic chain has to name one here — the global
		// ETHERSCAN_* settings cover built-ins only.
		IndexerProfile: "dynamic-provision-indexer",
		Slip44:         uint32(dynamicProvisionSlip44), NativeDecimals: 18,
	})
	if err != nil {
		t.Fatalf("encode dynamic meta: %v", err)
	}
	blockchainID := seedDynamicBindingNetwork(t, db, chainID)
	// The legacy native token row. Provision refuses a dynamic network without
	// exactly one — validateDynamicNativeDecimals cross-checks the metadata, the
	// legacy token and the canonical asset against each other, so all three must
	// agree on 18. Discovered by running the real path: no injected-struct test
	// reaches this check.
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
	catalog, err := runtimeconfig.ParseDynamicProfileCatalog(
		string(signers), string(nodes), string(indexers), true)
	if err != nil {
		t.Fatalf("parse the dynamic profile catalog: %v", err)
	}
	return catalog
}
