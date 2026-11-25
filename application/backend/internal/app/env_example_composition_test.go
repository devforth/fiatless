package app

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/app/chains"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// Commented means the line shows the code default; uncommented is a value shipped to operators.
type envExampleLine struct {
	Value     string
	Commented bool
	Number    int
}

// The name must be flush against '=' so prose in the file is never read as configuration.
var envExampleAssignment = regexp.MustCompile(`^(#\s*)?([A-Z][A-Z0-9_]*)=(.*)$`)

// Never restate a value from the file here: a test that hardcodes it agrees with itself.
func readEnvExample(t *testing.T) map[string]envExampleLine {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", ".env.example"))
	if err != nil {
		t.Fatalf("read the shipped .env.example: %v", err)
	}
	shipped := map[string]envExampleLine{}
	for index, line := range strings.Split(string(raw), "\n") {
		match := envExampleAssignment.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if match == nil {
			continue
		}
		// Last assignment wins, as in a dotenv loader.
		shipped[match[2]] = envExampleLine{
			Value: match[3], Commented: match[1] != "", Number: index + 1,
		}
	}
	// A parser that stopped matching would compose the code defaults and pass vacuously.
	if len(shipped) < 80 {
		t.Fatalf("parsed only %d assignments out of .env.example; the file and "+
			"this parser have diverged, so nothing below is reading the shipped "+
			"configuration", len(shipped))
	}
	return shipped
}

// go-envconfig applies a tag default only when a variable is absent; empty suppresses it, so commented lines are unset.
func installEnvExample(
	t *testing.T, shipped map[string]envExampleLine, supplied map[string]string,
) {
	t.Helper()
	names := make([]string, 0, len(shipped))
	for name := range shipped {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		line := shipped[name]
		value, operatorSupplied := supplied[name]
		switch {
		case operatorSupplied:
			t.Setenv(name, value)
		case line.Commented:
			// t.Setenv so the old value is restored afterwards; Unsetenv is what actually clears it.
			t.Setenv(name, "")
			_ = os.Unsetenv(name)
		default:
			t.Setenv(name, line.Value)
		}
	}
}

// Supplies only what the file asks an operator for, each name checked against the file first.
func TestShippedEnvExampleComposesTheDeploymentItDescribes(t *testing.T) {
	shipped := readEnvExample(t)

	// Uncommented and empty in the file: its convention for "no default, supply your own".
	operatorSupplied := map[string]string{
		"API_AUTH_KEYS_JSON":  compositionTestAPIKeys(),
		"ETHERSCAN_API_KEY":   "env-example-composition-key",
		"ETHEREUM_NODE_URL":   envExampleEVMNode(t),
		"WEBHOOK_SIGNING_KEY": strings.Repeat("A", 43),
	}
	for _, name := range sortedNames(operatorSupplied) {
		line, present := shipped[name]
		if !present {
			t.Fatalf("%s is not in .env.example at all, so this test is supplying "+
				"a value no operator is ever told about", name)
		}
		if line.Commented || strings.TrimSpace(line.Value) != "" {
			t.Fatalf(".env.example:%d no longer asks an operator for %s (commented=%v "+
				"value=%q). Either the code grew a default and this fixture should stop "+
				"supplying it, or the file stopped saying it is required",
				line.Number, name, line.Commented, line.Value)
		}
	}

	// Stubbed infrastructure only; faking configuration would defeat the test.
	fakedInfrastructure := map[string]string{
		"DATABASE_DSN": testutil.PostgresVerifiedRoleDSN(
			t, testutil.NewPostgresDB(t), testutil.PostgresRuntimeRole),
		"ETHERSCAN_BASE_URL": envExampleEVMIndexer(t),
	}
	for _, name := range sortedNames(fakedInfrastructure) {
		if _, present := shipped[name]; !present {
			t.Fatalf("%s is not in .env.example, so this test is standing in for an "+
				"endpoint the shipped configuration never mentions", name)
		}
	}

	// The one line the file says to uncomment: a built-in chain is enabled by its mnemonic alone.
	const mnemonic = "abandon abandon abandon abandon abandon abandon " +
		"abandon abandon abandon abandon abandon about"
	if line, present := shipped["ETHEREUM_WALLET_MNEMONIC"]; !present || !line.Commented {
		t.Fatal(".env.example no longer offers ETHEREUM_WALLET_MNEMONIC as a " +
			"commented line to uncomment, which is how it says a built-in chain " +
			"is enabled")
	}

	supplied := map[string]string{"ETHEREUM_WALLET_MNEMONIC": mnemonic}
	for name, value := range operatorSupplied {
		supplied[name] = value
	}
	for name, value := range fakedInfrastructure {
		supplied[name] = value
	}
	installEnvExample(t, shipped, supplied)

	cfg, err := config.LoadConfig()
	if err != nil {
		t.Fatalf("the shipped .env.example does not even load: %v", err)
	}
	application, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("the shipped .env.example does not compose an application: %v.\n"+
			"An operator who followed the file exactly gets this at startup, and "+
			"the file gives them no way to discover it beforehand", err)
	}
	if application == nil {
		t.Fatal("app.New returned no error and no App")
	}
	t.Cleanup(func() { _ = application.Scheduler.Shutdown() })

	if len(application.Chains) != 1 {
		names := make([]string, 0, len(application.Chains))
		for _, chain := range application.Chains {
			names = append(names, chain.Name())
		}
		t.Fatalf("the file enables one chain by its mnemonic but %d composed: %v",
			len(application.Chains), names)
	}
	if !strings.Contains(application.Chains[0].Name(), "EVM") {
		t.Fatalf("uncommenting ETHEREUM_WALLET_MNEMONIC composed %q",
			application.Chains[0].Name())
	}

	if err := application.StartTasks(); err != nil {
		t.Fatalf("StartTasks failed on the shipped configuration: %v", err)
	}
	if len(application.Scheduler.Jobs()) == 0 {
		t.Fatal("the shipped configuration scheduled no background work, so the " +
			"canonical ingestion the file says is on by default is not running")
	}

	if application.DepositWalletAllocationTask == nil {
		t.Fatal("no deposit-wallet allocation task composed, though " +
			"DEPOSIT_WALLET_WORKER_ENABLED defaults to true")
	}
	if allocation := application.DepositWalletAllocationTask; allocation.CycleDelay == nil ||
		*allocation.CycleDelay <= 0 || allocation.Timeout <= 0 {
		t.Fatalf("the deposit-wallet allocation task has no cadence or budget: cycle=%v timeout=%s",
			allocation.CycleDelay, allocation.Timeout)
	}
	provider, ok := application.Chains[0].(chains.TaskProvider)
	if !ok {
		t.Fatal("the composed chain contributes no background tasks")
	}
	for _, scheduled := range provider.Tasks() {
		if scheduled.CycleDelay != nil && *scheduled.CycleDelay <= 0 {
			t.Fatalf("recurring task %q composed with a zero cycle", scheduled.Name)
		}
		if scheduled.Timeout <= 0 {
			t.Fatalf("task %q composed with no timeout", scheduled.Name)
		}
	}
	ethereum := constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	if _, ok := application.DepositWalletAddressTypes[ethereum]; !ok {
		t.Fatalf("the composed deployment cannot allocate a deposit wallet on the "+
			"network MODE=%s selects for the mnemonic that enabled it; address "+
			"types: %v", cfg.Mode, application.DepositWalletAddressTypes)
	}

	if _, err := application.PublicAPIStore(); err != nil {
		t.Fatalf("the composed deployment cannot build its public API store: %v", err)
	}
}

func sortedNames(values map[string]string) []string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// MODE=testnet selects Sepolia; admission refuses a node whose eth_chainId disagrees.
const envExampleSepoliaChainID = 11155111

const envExampleNodeHead = int64(100)

// A real header: the canonical source hashes the header itself, and the indexer must confirm that hash.
func envExampleHeader(number int64) *types.Header {
	parent := common.Hash{}
	if number > 0 {
		parent = envExampleHeader(number - 1).Hash()
	}
	return &types.Header{
		ParentHash: parent, UncleHash: types.EmptyUncleHash,
		Root:        common.BigToHash(big.NewInt(envExampleSepoliaChainID)),
		TxHash:      types.EmptyTxsHash,
		ReceiptHash: types.EmptyReceiptsHash,
		Difficulty:  big.NewInt(0), Number: big.NewInt(number),
		GasLimit: 30_000_000, GasUsed: 0,
		// Fixed, not time.Now(): the node and the indexer must agree on the hash.
		Time: 1_700_000_000, Extra: []byte{}, BaseFee: big.NewInt(7),
	}
}

func envExampleEVMNode(t *testing.T) string {
	t.Helper()
	block := func(number int64) map[string]any {
		encoded, err := json.Marshal(envExampleHeader(number))
		if err != nil {
			t.Errorf("marshal header %d: %v", number, err)
		}
		var body map[string]any
		if err := json.Unmarshal(encoded, &body); err != nil {
			t.Errorf("decode header %d: %v", number, err)
		}
		body["transactions"] = []any{}
		body["uncles"] = []any{}
		return body
	}
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string          `json:"method"`
			Params []any           `json:"params"`
			ID     json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		var result any
		switch request.Method {
		case "eth_chainId":
			result = "0x" + strconv.FormatInt(envExampleSepoliaChainID, 16)
		case "eth_blockNumber":
			result = "0x" + strconv.FormatInt(envExampleNodeHead, 16)
		case "eth_getBlockByNumber":
			result = block(envExampleRequestedHeight(request.Params))
		case "eth_getBlockByHash":
			result = block(envExampleNodeHead)
		case "eth_getCode":
			result = "0x"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": request.ID, "result": result,
		})
	}))
	t.Cleanup(node.Close)
	return node.URL
}

func envExampleRequestedHeight(params []any) int64 {
	if len(params) == 0 {
		return envExampleNodeHead
	}
	tag, ok := params[0].(string)
	if !ok {
		return envExampleNodeHead
	}
	switch tag {
	case "latest", "safe", "finalized", "pending":
		return envExampleNodeHead
	}
	height, err := strconv.ParseInt(strings.TrimPrefix(tag, "0x"), 16, 64)
	if err != nil {
		return envExampleNodeHead
	}
	return height
}

// Without this stub, Provision's boundary check would call the real api.etherscan.io.
func envExampleEVMIndexer(t *testing.T) string {
	t.Helper()
	indexer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		if query.Get("module") != "proxy" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "0", "message": "No transactions found", "result": []any{},
			})
			return
		}
		tag := query.Get("tag")
		height, err := strconv.ParseInt(strings.TrimPrefix(tag, "0x"), 16, 64)
		if err != nil {
			t.Errorf("the indexer was asked for a non-numeric block %q", tag)
		}
		// Etherscan V2 keys on chainid; honour it, since a wrong chain is what the boundary verifier catches.
		if got := query.Get("chainid"); got != strconv.Itoa(envExampleSepoliaChainID) {
			t.Errorf("the indexer was asked about chain %q, not the network "+
				"MODE=testnet selects", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": 1,
			"result": map[string]any{
				"number": tag, "hash": envExampleHeader(height).Hash().Hex(),
			},
		})
	}))
	t.Cleanup(indexer.Close)
	return indexer.URL
}
