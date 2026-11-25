package blockchains

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fiatless/internal/apperr"
	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The fake node answers what each case declares: "the node serves that chain" is asserted, never observed.

const stagingAdmissionTimeout = 2 * time.Second

func stagingHandler(t *testing.T, db *gorm.DB, chainID int64, nodeChainIDHex string) *Handler {
	t.Helper()
	node := rpcChainIDServer(t, nodeChainIDHex, 0)
	t.Cleanup(node.Close)
	catalog := dynamicProfileCatalog(t, chainID, node.URL)
	return NewHandler(repositories.NewRepositories(db), catalog, stagingAdmissionTimeout)
}

func postBlockchain(t *testing.T, h *Handler, body any) (int, map[string]any) {
	t.Helper()
	raw, isRaw := body.(string)
	if !isRaw {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("encode request: %v", err)
		}
		raw = string(encoded)
	}
	request := testutil.AsAPIKey(t, httptest.NewRequest(http.MethodPost, "/api/v1/blockchains",
		bytes.NewReader([]byte(raw))), "console")
	recorder := httptest.NewRecorder()
	apperr.Wrap(h.CreateEVMChain)(recorder, request)
	var decoded map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("response %d is not JSON: %q", recorder.Code, recorder.Body.String())
	}
	return recorder.Code, decoded
}

func aggregateRowCounts(t *testing.T, db *gorm.DB, chainID int64) map[string]int64 {
	t.Helper()
	code := fmt.Sprintf("evm-%d", chainID)
	blockchainID := constants.DeriveBlockchainID(code)
	ids := map[string]uuid.UUID{
		"coins":       constants.DeriveCoinID(code + "-native"),
		"chains":      constants.DeriveChainID(code),
		"blockchains": blockchainID,
		"tokens":      constants.DeriveTokenID(blockchainID, ""),
	}
	counts := make(map[string]int64, len(ids))
	for table, id := range ids {
		var count int64
		if err := db.Table(table).Where("id = ?", id).Count(&count).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		counts[table] = count
	}
	var policies int64
	if err := db.Table("evm_fee_policies").Where("blockchain_id = ?", blockchainID).Count(&policies).Error; err != nil {
		t.Fatalf("count evm_fee_policies: %v", err)
	}
	counts["evm_fee_policies"] = policies
	return counts
}

func TestCreateEVMChainRouteStagesTheAggregateTheRestartLoads(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	h := stagingHandler(t, db, 137, "0x89")

	status, body := postBlockchain(t, h, validDynamicEVMRequest(137))
	if status != http.StatusAccepted {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	blockchainID := constants.DeriveBlockchainID("evm-137")
	if body["id"] != blockchainID.String() || body["status"] != "pending_restart" {
		t.Fatalf("body = %v, want id %s and status pending_restart", body, blockchainID)
	}

	wantMeta := runtimeconfig.DynamicEVMMetaV1{
		SchemaVersion: 1, Environment: "testnet", ChainID: 137,
		SignerProfile: "evm-hot-a", NodeProfile: "polygon-node", IndexerProfile: "polygon-indexer",
		Slip44: 60, NativeDecimals: 18,
	}
	metaBytes, err := json.Marshal(wantMeta)
	if err != nil {
		t.Fatal(err)
	}
	wantDigest := sha256.Sum256(metaBytes)
	if body["config_digest"] != hex.EncodeToString(wantDigest[:]) {
		t.Fatalf("config_digest = %v, want the digest of %s", body["config_digest"], metaBytes)
	}

	active, err := repositories.NewRepositories(db).Blockchain.GetActiveBlockchains(
		context.Background(), &models.Blockchain{Network: "EVM"})
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0].ID != blockchainID {
		t.Fatalf("active EVM blockchains = %d, want exactly the staged one", len(active))
	}
	staged := active[0]
	if staged.Chain.Code != "evm-137" || !staged.Chain.IsActive ||
		staged.Chain.NativeCoinID == nil || *staged.Chain.NativeCoinID != constants.DeriveCoinID("evm-137-native") ||
		staged.Chain.Symbol != "POL" || staged.Symbol != "POL" || staged.Name != "Polygon" {
		t.Fatalf("staged chain parent = %+v", staged.Chain)
	}
	if staged.ExplorerURL != "https://explorer.example.com/tx/{{tx_id}}" {
		t.Fatalf("explorer_url = %q, want the tx template appended", staged.ExplorerURL)
	}
	if staged.Meta == nil || !equalJSON([]byte(*staged.Meta), metaBytes) {
		t.Fatalf("blockchains.meta = %v, want %s", staged.Meta, metaBytes)
	}
	var native models.Token
	if err := db.First(&native, "blockchain_id = ? AND type = ?", blockchainID, models.TokenTypeNative).Error; err != nil {
		t.Fatalf("native token: %v", err)
	}
	if native.Decimals != 18 || native.CoinID != constants.DeriveCoinID("evm-137-native") ||
		native.ContractAddress != nil || native.Symbol != "POL" {
		t.Fatalf("native token = %+v", native)
	}

	status, replay := postBlockchain(t, h, validDynamicEVMRequest(137))
	if status != http.StatusAccepted || replay["id"] != body["id"] || replay["config_digest"] != body["config_digest"] {
		t.Fatalf("replay status = %d, body = %v", status, replay)
	}
	for table, count := range aggregateRowCounts(t, db, 137) {
		if count != 1 {
			t.Fatalf("%s rows after replay = %d, want 1", table, count)
		}
	}

	conflicting := validDynamicEVMRequest(137)
	conflicting.NodeProfile = "polygon-node-b"
	status, conflict := postBlockchain(t, h, conflicting)
	if status != http.StatusConflict || errorMessage(conflict) != "Dynamic EVM configuration conflicts with the existing chain" {
		t.Fatalf("conflict status = %d, body = %v", status, conflict)
	}
	var persisted models.Blockchain
	if err := db.First(&persisted, "id = ?", blockchainID).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.Meta == nil || !equalJSON([]byte(*persisted.Meta), metaBytes) {
		t.Fatalf("conflict changed the staged metadata: %v", persisted.Meta)
	}
}

func TestCreateEVMChainRouteRefusesBeforeWritingAnything(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	withField := func(mutate func(*CreateEVMChainRequestBody)) CreateEVMChainRequestBody {
		request := validDynamicEVMRequest(137)
		mutate(&request)
		return request
	}
	cases := []struct {
		name       string
		nodeChain  string
		body       any
		wantStatus int
		wantError  string
	}{
		{
			name: "signer profile the catalog does not hold", nodeChain: "0x89",
			body:       withField(func(r *CreateEVMChainRequestBody) { r.SignerProfile = "missing-signer" }),
			wantStatus: http.StatusBadRequest,
			wantError:  `Invalid dynamic EVM configuration: dynamic EVM signer profile "missing-signer" is unavailable for testnet`,
		},
		{
			name: "node profile bound to another chain", nodeChain: "0x89",
			body:       withField(func(r *CreateEVMChainRequestBody) { r.NodeProfile = "other-chain-node" }),
			wantStatus: http.StatusBadRequest,
			wantError:  `Invalid dynamic EVM configuration: dynamic EVM node profile "other-chain-node" is unavailable for testnet chain 137`,
		},
		{
			name: "indexer profile the catalog does not hold", nodeChain: "0x89",
			body:       withField(func(r *CreateEVMChainRequestBody) { r.IndexerProfile = "missing-indexer" }),
			wantStatus: http.StatusBadRequest,
			wantError:  `Invalid dynamic EVM configuration: dynamic EVM indexer profile "missing-indexer" is unavailable for testnet`,
		},
		{
			name: "built-in chain id", nodeChain: "0x89",
			body:       withField(func(r *CreateEVMChainRequestBody) { r.ChainID = 1 }),
			wantStatus: http.StatusBadRequest,
			wantError:  "Invalid dynamic EVM configuration: built-in Ethereum and BSC chain IDs cannot be configured as dynamic EVM networks",
		},
		{
			name: "chain id that is not a positive EIP-155 id", nodeChain: "0x89",
			body:       withField(func(r *CreateEVMChainRequestBody) { r.ChainID = 0 }),
			wantStatus: http.StatusBadRequest,
			wantError:  "Invalid dynamic EVM configuration: positive chain ID and non-blank chain/native names and symbols are required",
		},
		{
			name: "native decimals other than 18", nodeChain: "0x89",
			body:       withField(func(r *CreateEVMChainRequestBody) { six := 6; r.NativeDecimals = &six }),
			wantStatus: http.StatusBadRequest,
			wantError:  "Invalid dynamic EVM configuration: v1 requires explicit native_decimals=18 and an explicit slip44 below 2^31",
		},
		{
			// No default fits every chain's wei, so the operator names them with the network.
			name: "no fee limits", nodeChain: "0x89",
			body: withField(func(r *CreateEVMChainRequestBody) {
				r.MaximumGasLimit, r.MaximumFeePerGasAtomic, r.MaximumTotalFeeAtomic = 0, "", ""
			}),
			wantStatus: http.StatusBadRequest,
			wantError:  "Invalid dynamic EVM configuration: maximum_gas_limit must be a whole number of gas above 0",
		},
		{
			name: "a fee ceiling with a leading zero", nodeChain: "0x89",
			body:       withField(func(r *CreateEVMChainRequestBody) { r.MaximumTotalFeeAtomic = "0100" }),
			wantStatus: http.StatusBadRequest,
			wantError:  "Invalid dynamic EVM configuration: maximum_total_fee_atomic must be a whole number of wei above 0",
		},
		{
			name: "node serving a different chain", nodeChain: "0x1",
			body:       validDynamicEVMRequest(137),
			wantStatus: http.StatusBadRequest,
			wantError:  `Dynamic EVM node preflight failed: node profile "polygon-node" did not report chain ID 137 within 2s`,
		},
		{
			name: "field the schema does not know", nodeChain: "0x89",
			body: `{"name":"Polygon","symbol":"POL","chain_id":137,"native_name":"Polygon","native_symbol":"POL",` +
				`"native_decimals":18,"slip44":60,"signer_profile":"evm-hot-a","node_profile":"polygon-node",` +
				`"indexer_profile":"polygon-indexer","rpc_url":"https://rpc.example.com"}`,
			wantStatus: http.StatusBadRequest,
			wantError:  "invalid request body",
		},
		{
			name: "null body", nodeChain: "0x89", body: "null",
			wantStatus: http.StatusBadRequest, wantError: "Invalid request body",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := stagingHandler(t, db, 137, tc.nodeChain)
			status, body := postBlockchain(t, h, tc.body)
			if status != tc.wantStatus || errorMessage(body) != tc.wantError {
				t.Fatalf("status = %d, error = %q; want %d %q", status, errorMessage(body), tc.wantStatus, tc.wantError)
			}
			for _, secret := range []string{routeTestMnemonic, routeTestAPIKey, "ROUTE_TEST_", "127.0.0.1"} {
				if strings.Contains(fmt.Sprint(body["error"]), secret) {
					t.Fatalf("public error carries deployment detail %q: %v", secret, body["error"])
				}
			}
			for _, chainID := range []int64{137, 1, 0} {
				for table, count := range aggregateRowCounts(t, db, chainID) {
					if count != 0 {
						t.Fatalf("%s rows for evm-%d after a refusal = %d, want 0", table, chainID, count)
					}
				}
			}
		})
	}
}

// The error envelope's code and message; empty when the body is not one.
func errorCode(body map[string]any) string {
	detail, _ := body["error"].(map[string]any)
	code, _ := detail["code"].(string)
	return code
}

func errorMessage(body map[string]any) string {
	detail, _ := body["error"].(map[string]any)
	message, _ := detail["message"].(string)
	return message
}
