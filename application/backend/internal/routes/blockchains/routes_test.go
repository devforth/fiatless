package blockchains

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	evmprovisioning "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

const routeTestMnemonic = "test test test test test test test test test test test junk"

func TestPrepareDynamicEVMCreatePersistsOnlyProfileReferences(t *testing.T) {
	catalog := dynamicProfileCatalog(t, 137, "https://rpc.example.com/deployment-owned-endpoint")
	prepared, err := prepareDynamicEVMCreate(validDynamicEVMRequest(137), catalog, runtimeconfig.DynamicEnvironmentTestnet)
	if err != nil {
		t.Fatalf("prepare dynamic EVM: %v", err)
	}
	if prepared.Digest == "" {
		t.Fatal("config digest is empty")
	}

	raw := []byte(*prepared.Blockchain.Meta)
	for _, forbidden := range []string{
		"mnemonic_env", "passphrase_env", "rpc_url", "rpc_url_env", "provider", "ROUTE_TEST_SIGNER_MNEMONIC",
		"ROUTE_TEST_RPC_URL", routeTestMnemonic, "deployment-owned-endpoint",
	} {
		if bytes.Contains(raw, []byte(forbidden)) {
			t.Fatalf("metadata contains deployment-owned detail %q: %s", forbidden, raw)
		}
	}

	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	wantKeys := map[string]bool{
		"schema_version": true, "environment": true, "chain_id": true,
		"signer_profile": true, "node_profile": true,
		"slip44": true, "native_decimals": true,
	}
	if len(decoded) != len(wantKeys) {
		t.Fatalf("metadata keys = %#v, want exactly %#v", decoded, wantKeys)
	}
	for key := range decoded {
		if !wantKeys[key] {
			t.Fatalf("unexpected metadata key %q in %s", key, raw)
		}
	}
	if decoded["schema_version"] != float64(runtimeconfig.DynamicEVMSchemaVersion) ||
		decoded["environment"] != runtimeconfig.DynamicEnvironmentTestnet ||
		decoded["signer_profile"] != "evm-hot-a" ||
		decoded["node_profile"] != "polygon-node" ||
		decoded["native_decimals"] != float64(18) {
		t.Fatalf("metadata = %#v", decoded)
	}
	if prepared.node.ID != "polygon-node" || prepared.node.RPCURL == "" {
		t.Fatalf("resolved node was not retained for admission preflight: %#v", prepared.node)
	}
}

// A console-added network belongs to the process's mode: its profiles must be that mode's, and its metadata says so.
func TestADynamicEVMNetworkTakesTheProcessMode(t *testing.T) {
	catalog := dynamicProfileCatalog(t, 137, "")
	mainnet := validDynamicEVMRequest(137)
	mainnet.SignerProfile, mainnet.NodeProfile = "main-signer", "main-node"
	prepared, err := prepareDynamicEVMCreate(mainnet, catalog, runtimeconfig.DynamicEnvironmentMainnet)
	if err != nil {
		t.Fatalf("prepare a mainnet network: %v", err)
	}
	var meta runtimeconfig.DynamicEVMMetaV1
	if err := json.Unmarshal(*prepared.Blockchain.Meta, &meta); err != nil ||
		meta.Environment != runtimeconfig.DynamicEnvironmentMainnet {
		t.Fatalf("a mainnet process staged metadata %+v (%v), want environment mainnet", meta, err)
	}
	if _, err := prepareDynamicEVMCreate(validDynamicEVMRequest(137), catalog,
		runtimeconfig.DynamicEnvironmentMainnet); err == nil || !strings.Contains(err.Error(), "unavailable for mainnet") {
		t.Fatalf("a mainnet process took testnet profiles: %v", err)
	}
	if _, err := prepareDynamicEVMCreate(mainnet, catalog,
		runtimeconfig.DynamicEnvironmentTestnet); err == nil || !strings.Contains(err.Error(), "unavailable for testnet") {
		t.Fatalf("a testnet process took mainnet profiles: %v", err)
	}
}

func TestPrepareDynamicEVMCreateRejectsReservedBuiltinChainIDs(t *testing.T) {
	catalog := dynamicProfileCatalog(t, 137, "https://rpc.example.com")
	for _, chainID := range []int64{1, 56, 97, 11155111} {
		t.Run(fmt.Sprintf("chain_%d", chainID), func(t *testing.T) {
			req := validDynamicEVMRequest(chainID)
			_, err := prepareDynamicEVMCreate(req, catalog, runtimeconfig.DynamicEnvironmentTestnet)
			if err == nil || !strings.Contains(err.Error(), "built-in") {
				t.Fatalf("reserved chain %d error = %v", chainID, err)
			}
		})
	}
}

func TestPrepareDynamicEVMCreateRejectsUnsafeExplorerSchemes(t *testing.T) {
	catalog := dynamicProfileCatalog(t, 137, "https://rpc.example.com")
	for name, explorerURL := range map[string]string{
		"http":        "http://explorer.example.com",
		"websocket":   "wss://explorer.example.com",
		"ftp":         "ftp://explorer.example.com",
		"file":        "file:///etc/passwd",
		"javascript":  "javascript:alert(1)",
		"credentials": "https://user:password@explorer.example.com",
		"fragment":    "https://explorer.example.com/#credential",
	} {
		t.Run(name, func(t *testing.T) {
			req := validDynamicEVMRequest(137)
			req.ExplorerURL = explorerURL
			if _, err := prepareDynamicEVMCreate(req, catalog, runtimeconfig.DynamicEnvironmentTestnet); err == nil {
				t.Fatalf("unsafe explorer URL %q was accepted", explorerURL)
			}
		})
	}
}

// Merchants get the template and the console links to it: the text rule of the network's name, the host and port rules of
// a webhook URL.
func TestAnExplorerURLIsPlainTextOnAnASCIIHost(t *testing.T) {
	padding := strings.Repeat("a", 2048-len("https://scan.example/"))
	for name, tc := range map[string]struct{ raw, want, refusal string }{
		"a bidi override in the path": {raw: "https://scan.example/\u202ext/{{tx_id}}", refusal: "none a control, format"},
		"a zero-width space":          {raw: "https://scan.example/a\u200bb/{{tx_id}}", refusal: "none a control, format"},
		"a replacement character":     {raw: "https://scan.example/\ufffd/{{tx_id}}", refusal: "replacement character"},
		"2049 characters":             {raw: "https://scan.example/" + padding + "a", refusal: "at most 2048 characters"},
		"2048 characters":             {raw: "https://scan.example/" + padding, want: "https://scan.example/" + padding + "/tx/{{tx_id}}"},
		"a Cyrillic look-alike host":  {raw: "https://\u0435therscan.io/tx/{{tx_id}}", refusal: "host must be ASCII"},
		"the same host escaped":       {raw: "https://%D0%B5therscan.io/tx/{{tx_id}}", refusal: "host must be ASCII"},
		"its xn-- form":               {raw: "https://xn--therscan-2nf.io/tx/{{tx_id}}", want: "https://xn--therscan-2nf.io/tx/{{tx_id}}"},
		"port 0":                      {raw: "https://scan.example:0/tx/{{tx_id}}", refusal: "port must be 1 to 65535"},
		"port 65536":                  {raw: "https://scan.example:65536/tx/{{tx_id}}", refusal: "port must be 1 to 65535"},
		"port 65535":                  {raw: "https://scan.example:65535/", want: "https://scan.example:65535/tx/{{tx_id}}"},
	} {
		got, err := canonicalExplorerURL(tc.raw)
		if tc.refusal == "" && (err != nil || got != tc.want) {
			t.Errorf("%s = %.80q, %v; want %.80q", name, got, err, tc.want)
		}
		if tc.refusal != "" && (err == nil || !strings.Contains(err.Error(), tc.refusal)) {
			t.Errorf("%s = %.80q, %v; want a refusal naming %q", name, got, err, tc.refusal)
		}
	}
}

func TestPrepareDynamicEVMCreateRejectsInvalidAndIncompatibleProfiles(t *testing.T) {
	catalog := dynamicProfileCatalog(t, 137, "https://rpc.example.com/private-credential")
	tests := []struct {
		name   string
		mutate func(*CreateEVMChainRequestBody)
	}{
		{name: "missing signer", mutate: func(req *CreateEVMChainRequestBody) { req.SignerProfile = "missing-signer" }},
		{name: "mainnet signer", mutate: func(req *CreateEVMChainRequestBody) { req.SignerProfile = "main-signer" }},
		{name: "missing node", mutate: func(req *CreateEVMChainRequestBody) { req.NodeProfile = "missing-node" }},
		{name: "mainnet node", mutate: func(req *CreateEVMChainRequestBody) { req.NodeProfile = "main-node" }},
		{name: "different chain node", mutate: func(req *CreateEVMChainRequestBody) { req.NodeProfile = "other-chain-node" }},
		{name: "invalid profile syntax", mutate: func(req *CreateEVMChainRequestBody) { req.NodeProfile = "UPPERCASE" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			req := validDynamicEVMRequest(137)
			test.mutate(&req)
			_, err := prepareDynamicEVMCreate(req, catalog, runtimeconfig.DynamicEnvironmentTestnet)
			if err == nil {
				t.Fatal("unavailable or incompatible profile was accepted")
			}
			for _, secret := range []string{routeTestMnemonic, "private-credential", "ROUTE_TEST_RPC_URL"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("profile resolution error exposes deployment detail %q: %v", secret, err)
				}
			}
		})
	}
}

func TestPrepareDynamicEVMCreateRejectsInvalidV1AssetContract(t *testing.T) {
	catalog := dynamicProfileCatalog(t, 137, "https://rpc.example.com")
	for name, mutate := range map[string]func(*CreateEVMChainRequestBody){
		"non-positive chain": func(req *CreateEVMChainRequestBody) { req.ChainID = 0 },
		"invalid decimals":   func(req *CreateEVMChainRequestBody) { value := 6; req.NativeDecimals = &value },
		"missing decimals":   func(req *CreateEVMChainRequestBody) { req.NativeDecimals = nil },
		"missing slip44":     func(req *CreateEVMChainRequestBody) { req.Slip44 = nil },
		"hardened slip44": func(req *CreateEVMChainRequestBody) {
			value := uint32(1 << 31)
			req.Slip44 = &value
		},
	} {
		t.Run(name, func(t *testing.T) {
			req := validDynamicEVMRequest(137)
			mutate(&req)
			if _, err := prepareDynamicEVMCreate(req, catalog, runtimeconfig.DynamicEnvironmentTestnet); err == nil {
				t.Fatal("invalid v1 request was accepted")
			}
		})
	}
}

func TestVerifyDynamicEVMNode(t *testing.T) {
	t.Run("matching identity", func(t *testing.T) {
		server := rpcChainIDServer(t, "0x89", 0)
		defer server.Close()
		node := runtimeconfig.ResolvedDynamicNodeProfile{ID: "polygon-node", ChainID: 137, RPCURL: server.URL, RPS: 1000, AllowPrivate: true}
		if err := verifyDynamicEVMNode(context.Background(), node, 137); err != nil {
			t.Fatalf("verify matching node: %v", err)
		}
	})

	t.Run("mismatched identity", func(t *testing.T) {
		server := rpcChainIDServer(t, "0x1", 0)
		defer server.Close()
		node := runtimeconfig.ResolvedDynamicNodeProfile{ID: "polygon-node", ChainID: 137, RPCURL: server.URL, RPS: 1000, AllowPrivate: true}
		err := verifyDynamicEVMNode(context.Background(), node, 137)
		var preflightErr *dynamicNodePreflightError
		if err == nil || !errors.As(err, &preflightErr) ||
			preflightErr.cause == nil || !strings.Contains(preflightErr.cause.Error(), "differs from configured") {
			t.Fatalf("mismatched node error = %v, wrapped cause = %#v", err, preflightErr)
		}
	})

	t.Run("deadline", func(t *testing.T) {
		server := rpcChainIDServer(t, "0x89", time.Second)
		defer server.Close()
		node := runtimeconfig.ResolvedDynamicNodeProfile{ID: "polygon-node", ChainID: 137, RPCURL: server.URL, RPS: 1000, AllowPrivate: true}
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer cancel()
		err := verifyDynamicEVMNode(ctx, node, 137)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("deadline error = %v, want context deadline exceeded", err)
		}
	})
}

func TestProvisionDynamicEVMIsAtomicIdempotentAndConflictSafe(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	catalog := dynamicProfileCatalog(t, 137, "https://rpc.example.com")
	prepared, err := prepareDynamicEVMCreate(validDynamicEVMRequest(137), catalog, runtimeconfig.DynamicEnvironmentTestnet)
	if err != nil {
		t.Fatal(err)
	}
	if err := evmprovisioning.StageDynamic(context.Background(), db, prepared.DynamicNetwork, "operator:test"); err != nil {
		t.Fatalf("first provision: %v", err)
	}
	if err := evmprovisioning.StageDynamic(context.Background(), db, prepared.DynamicNetwork, "operator:test"); err != nil {
		t.Fatalf("idempotent replay: %v", err)
	}

	conflictingRequest := validDynamicEVMRequest(137)
	conflictingRequest.NodeProfile = "polygon-node-b"
	conflicting, err := prepareDynamicEVMCreate(conflictingRequest, catalog, runtimeconfig.DynamicEnvironmentTestnet)
	if err != nil {
		t.Fatal(err)
	}
	if err := evmprovisioning.StageDynamic(context.Background(), db, conflicting.DynamicNetwork, "operator:test"); !errors.Is(err, evmprovisioning.ErrDynamicConflict) {
		t.Fatalf("conflicting immutable replay = %v, want conflict", err)
	}
	// Its fee limits are the first revision; a replay with others is refused, as the network page changes them.
	otherFees := validDynamicEVMRequest(137)
	otherFees.MaximumTotalFeeAtomic = "1"
	otherFeePrepared, err := prepareDynamicEVMCreate(otherFees, catalog, runtimeconfig.DynamicEnvironmentTestnet)
	if err != nil {
		t.Fatal(err)
	}
	if err := evmprovisioning.StageDynamic(context.Background(), db, otherFeePrepared.DynamicNetwork, "operator:test"); !errors.Is(err, evmprovisioning.ErrDynamicConflict) ||
		!strings.Contains(err.Error(), "fee policy") {
		t.Fatalf("a replay with other fee limits = %v, want the fee policy conflict", err)
	}
	newest, _, err := evmoutbound.NewestPolicies(context.Background(), db, []uuid.UUID{prepared.Blockchain.ID})
	if err != nil {
		t.Fatal(err)
	}
	staged, ok := newest[prepared.Blockchain.ID]
	if !ok || staged.Revision != 1 || staged.Policy.MaximumGasLimit != 200_000 ||
		staged.Policy.MaximumFeePerGasAtomic.String() != "300000000000" ||
		staged.Policy.MaximumTotalFeeAtomic.String() != "60000000000000000" ||
		staged.Policy.BaseFeeHeadroomBPS != evmoutbound.DefaultBaseFeeHeadroomBPS {
		t.Fatalf("the staged fee policy = %+v (%v), want revision 1 at the request's limits", staged, ok)
	}

	for table, id := range map[string]uuid.UUID{
		"coins": prepared.Coin.ID, "chains": prepared.Chain.ID, "blockchains": prepared.Blockchain.ID,
	} {
		var count int64
		if err := db.Table(table).Where("id = ?", id).Count(&count).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 1 {
			t.Fatalf("%s rows = %d, want 1", table, count)
		}
	}

	var persisted models.Blockchain
	if err := db.First(&persisted, "id = ?", prepared.Blockchain.ID).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.Meta == nil || !equalJSON([]byte(*persisted.Meta), []byte(*prepared.Blockchain.Meta)) {
		gotMeta := "<nil>"
		if persisted.Meta != nil {
			gotMeta = string(*persisted.Meta)
		}
		t.Fatalf("conflict changed immutable metadata: got %s want %s", gotMeta, *prepared.Blockchain.Meta)
	}
}

func TestProvisionDynamicEVMRollsBackAggregateOnLateFailure(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	catalog := dynamicProfileCatalog(t, 8453, "https://rpc.example.com")
	prepared, err := prepareDynamicEVMCreate(validDynamicEVMRequest(8453), catalog, runtimeconfig.DynamicEnvironmentTestnet)
	if err != nil {
		t.Fatal(err)
	}
	// The fee policy is written after the coin, chain and blockchain rows, and refuses a blank author.
	err = evmprovisioning.StageDynamic(context.Background(), db, prepared.DynamicNetwork, " ")
	testutil.RequireRefusal(t, err, "23514", "ck_evm_fee_policies_created_by", "stage with a blank operator")
	for table, id := range map[string]uuid.UUID{
		"coins": prepared.Coin.ID, "chains": prepared.Chain.ID, "blockchains": prepared.Blockchain.ID,
	} {
		var count int64
		if err := db.Table(table).Where("id = ?", id).Count(&count).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("%s rows after rollback = %d, want 0", table, count)
		}
	}
}

func TestProvisionDynamicEVMConcurrentReplay(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	catalog := dynamicProfileCatalog(t, 42161, "https://rpc.example.com")
	prepared, err := prepareDynamicEVMCreate(validDynamicEVMRequest(42161), catalog, runtimeconfig.DynamicEnvironmentTestnet)
	if err != nil {
		t.Fatal(err)
	}
	const workers = 8
	errs := make(chan error, workers)
	var start sync.WaitGroup
	start.Add(1)
	for range workers {
		go func() {
			start.Wait()
			errs <- evmprovisioning.StageDynamic(context.Background(), db, prepared.DynamicNetwork, "operator:test")
		}()
	}
	start.Done()
	for range workers {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent replay: %v", err)
		}
	}
	var blockchains []models.Blockchain
	if err := db.Where("id = ?", prepared.Blockchain.ID).Find(&blockchains).Error; err != nil {
		t.Fatal(err)
	}
	if len(blockchains) != 1 || blockchains[0].Meta == nil ||
		!equalJSON([]byte(*blockchains[0].Meta), []byte(*prepared.Blockchain.Meta)) {
		t.Fatalf("persisted blockchain rows = %#v", blockchains)
	}
}

func validDynamicEVMRequest(chainID int64) CreateEVMChainRequestBody {
	decimals, slip44 := 18, uint32(60)
	return CreateEVMChainRequestBody{
		Name: "Polygon", Symbol: "POL", ChainID: chainID,
		ExplorerURL: "https://explorer.example.com", NativeName: "Polygon",
		NativeSymbol: "POL", NativeDecimals: &decimals, Slip44: &slip44,
		SignerProfile: "evm-hot-a", NodeProfile: "polygon-node",
		MaximumGasLimit: 200_000, MaximumFeePerGasAtomic: "300000000000", MaximumTotalFeeAtomic: "60000000000000000",
	}
}

func dynamicProfileCatalog(t *testing.T, chainID int64, rpcURL string) *runtimeconfig.DynamicProfileCatalog {
	t.Helper()
	if rpcURL == "" {
		rpcURL = "https://rpc.example.com"
	}
	t.Setenv("ROUTE_TEST_SIGNER_MNEMONIC", routeTestMnemonic)
	t.Setenv("ROUTE_TEST_MAIN_SIGNER_MNEMONIC", routeTestMnemonic)
	t.Setenv("ROUTE_TEST_RPC_URL", rpcURL)
	t.Setenv("ROUTE_TEST_MAIN_RPC_URL", rpcURL)

	signers := []runtimeconfig.DynamicSignerProfileConfig{
		{ID: "evm-hot-a", Environment: runtimeconfig.DynamicEnvironmentTestnet, MnemonicEnv: "ROUTE_TEST_SIGNER_MNEMONIC"},
		{ID: "main-signer", Environment: runtimeconfig.DynamicEnvironmentMainnet, MnemonicEnv: "ROUTE_TEST_MAIN_SIGNER_MNEMONIC"},
	}
	nodes := []runtimeconfig.DynamicNodeProfileConfig{
		{ID: "polygon-node", Environment: runtimeconfig.DynamicEnvironmentTestnet, ChainID: chainID, Provider: "approved-rpc", RPCURLEnv: "ROUTE_TEST_RPC_URL", RPS: 10},
		{ID: "polygon-node-b", Environment: runtimeconfig.DynamicEnvironmentTestnet, ChainID: chainID, Provider: "approved-rpc", RPCURLEnv: "ROUTE_TEST_RPC_URL", RPS: 10},
		{ID: "other-chain-node", Environment: runtimeconfig.DynamicEnvironmentTestnet, ChainID: chainID + 1, Provider: "approved-rpc", RPCURLEnv: "ROUTE_TEST_RPC_URL", RPS: 10},
		{ID: "main-node", Environment: runtimeconfig.DynamicEnvironmentMainnet, ChainID: chainID, Provider: "approved-rpc", RPCURLEnv: "ROUTE_TEST_MAIN_RPC_URL", RPS: 10},
	}
	catalog, err := runtimeconfig.ParseDynamicProfileCatalog(mustJSON(t, signers), mustJSON(t, nodes), true)
	if err != nil {
		t.Fatalf("parse dynamic profile catalog: %v", err)
	}
	return catalog
}

func rpcChainIDServer(t *testing.T, chainIDHex string, delay time.Duration) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			JSONRPC string          `json:"jsonrpc"`
			Method  string          `json:"method"`
			ID      json.RawMessage `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid JSON-RPC request", http.StatusBadRequest)
			return
		}
		if request.JSONRPC != "2.0" || request.Method != "eth_chainId" {
			http.Error(w, "unexpected JSON-RPC method", http.StatusBadRequest)
			return
		}
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": request.ID, "result": chainIDHex,
		}); err != nil {
			t.Errorf("encode JSON-RPC response: %v", err)
		}
	}))
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	return string(raw)
}

func equalJSON(left, right []byte) bool {
	var leftValue, rightValue any
	if json.Unmarshal(left, &leftValue) != nil || json.Unmarshal(right, &rightValue) != nil {
		return false
	}
	return reflect.DeepEqual(leftValue, rightValue)
}
