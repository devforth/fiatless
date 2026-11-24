package app

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/constants"
	"fiatless/internal/models"

	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const deadDynamicEVMChainID int64 = 80003

// A staged network whose node is down at boot is reported; the process and every other chain run.
func TestADeadDynamicEVMNodeLeavesEveryOtherChainRunning(t *testing.T) {
	admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	stageDynamicEVMNetwork(t, admin, deadDynamicEVMChainID)
	dead := httptest.NewServer(nil)
	dead.Close()
	t.Setenv("APP_DYNAMIC_RPC_URL", dead.URL+"/rpc-path-secret?key=query-secret")
	t.Setenv("APP_DYNAMIC_MNEMONIC",
		"abandon abandon abandon abandon abandon abandon "+
			"abandon abandon abandon abandon abandon about")
	t.Setenv("APP_DYNAMIC_INDEXER_KEY", "app-dynamic-indexer-key")
	t.Setenv("EVM_DYNAMIC_ALLOW_PRIVATE_ENDPOINTS", "true")
	t.Setenv("EVM_DYNAMIC_SIGNER_PROFILES_JSON",
		`[{"id":"app-signer","environment":"testnet","mnemonic_env":"APP_DYNAMIC_MNEMONIC"}]`)
	t.Setenv("EVM_DYNAMIC_NODE_PROFILES_JSON", fmt.Sprintf(
		`[{"id":"app-node","environment":"testnet","chain_id":%d,"provider":"approved-rpc",`+
			`"rpc_url_env":"APP_DYNAMIC_RPC_URL","rps":50}]`, deadDynamicEVMChainID))
	t.Setenv("EVM_DYNAMIC_INDEXER_PROFILES_JSON",
		`[{"id":"app-indexer","environment":"testnet","provider":"etherscan_v2",`+
			`"base_url":"https://api.etherscan.io/v2/api","api_key_env":"APP_DYNAMIC_INDEXER_KEY","rps":2}]`)

	application := composeApp(t)

	var composed []string
	for _, chain := range application.Chains {
		composed = append(composed, chain.Name())
	}
	if len(composed) != 1 || composed[0] != "Bitcoin" {
		t.Fatalf("composed %v, want Bitcoin running beside the EVM network left out", composed)
	}
	if len(application.ChainFailures) != 1 {
		t.Fatalf("ChainFailures = %#v, want exactly the dead EVM network", application.ChainFailures)
	}
	failure := application.ChainFailures[0]
	reason := failure.Err.Error()
	if failure.Chain != "EVM (Ethereum/BSC)" ||
		!strings.Contains(reason, fmt.Sprintf("eip155:%d", deadDynamicEVMChainID)) ||
		!strings.Contains(reason, "dynamic EVM node identity preflight failed") {
		t.Fatalf("the recorded failure %s: %q does not name the network and why it is out",
			failure.Chain, reason)
	}
	for _, secret := range []string{"rpc-path-secret", "query-secret"} {
		if strings.Contains(reason, secret) {
			t.Fatalf("the failure /readyz serves unauthenticated leaked %q: %s", secret, reason)
		}
	}

	// Still the operator's: the next restart must try the network again.
	var active bool
	if err := admin.Raw(`SELECT is_active FROM chains WHERE code = ?`,
		fmt.Sprintf("evm-%d", deadDynamicEVMChainID)).Scan(&active).Error; err != nil {
		t.Fatalf("read the staged chain: %v", err)
	}
	if !active {
		t.Fatal("one boot with a dead node switched the staged chain off; no later " +
			"restart loads it and the console refuses to stage it again")
	}

	if err := application.StartTasks(); err != nil {
		t.Fatalf("StartTasks failed while one EVM network was left out: %v", err)
	}
	if len(application.Scheduler.Jobs()) == 0 {
		t.Fatal("nothing was scheduled, so 'every other chain runs' is unproven")
	}
}

func stageDynamicEVMNetwork(t *testing.T, db *gorm.DB, chainID int64) {
	t.Helper()
	stageDynamicEVMNetworkWith(t, db, runtimeconfig.DynamicEVMMetaV1{
		SchemaVersion: runtimeconfig.DynamicEVMSchemaVersion, Environment: "testnet",
		ChainID: chainID, SignerProfile: "app-signer", NodeProfile: "app-node",
		IndexerProfile: "app-indexer", Slip44: 60, NativeDecimals: 18,
	})
}

// The four rows the console's Add EVM Chain door stages.
func stageDynamicEVMNetworkWith(t *testing.T, db *gorm.DB, meta runtimeconfig.DynamicEVMMetaV1) {
	t.Helper()
	code := fmt.Sprintf("evm-%d", meta.ChainID)
	coinID := constants.DeriveCoinID(code + "-native")
	chainRowID := constants.DeriveChainID(code)
	blockchainID := constants.DeriveBlockchainID(code)
	encoded, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	stored := datatypes.JSON(encoded)
	for _, row := range []any{
		&models.Coin{ID: coinID, Code: code + "-native", Name: code, Symbol: "DYN", IsActive: true},
		&models.Chain{ID: chainRowID, Code: code, Name: code, Symbol: "DYN",
			NativeCoinID: &coinID, IsActive: true},
		&models.Blockchain{ID: blockchainID, ChainID: chainRowID, Name: code, Symbol: "DYN",
			Network: "EVM", Meta: &stored},
		&models.Token{ID: constants.DeriveTokenID(blockchainID, ""), CoinID: coinID,
			Name: code, Symbol: "DYN", Type: models.TokenTypeNative, Decimals: 18,
			BlockchainID: blockchainID},
	} {
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("stage the dynamic network: %v", err)
		}
	}
}
