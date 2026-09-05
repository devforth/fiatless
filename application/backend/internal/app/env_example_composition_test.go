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

// envExampleLine is one NAME=VALUE assignment as .env.example ships it.
//
// Commented is the whole point: the file's own header says a commented line
// "shows the built-in default (uncomment only to override)", so a commented
// assignment is a claim about the CODE and an uncommented one is a value this
// repository actually ships to operators.
type envExampleLine struct {
	Value     string
	Commented bool
	Number    int
}

// envExampleAssignment matches an assignment and records whether it was
// commented out. The name must be flush against `=` so ordinary prose — which
// this file has a great deal of — cannot be read as configuration.
var envExampleAssignment = regexp.MustCompile(`^(#\s*)?([A-Z][A-Z0-9_]*)=(.*)$`)

// readEnvExample parses the shipped file. Nothing here restates a value from
// it: a test that hardcoded the same settings twice would agree with itself
// while the file drifted away from both.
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
		// Last assignment wins, exactly as a dotenv loader resolves a name the
		// file mentions more than once.
		shipped[match[2]] = envExampleLine{
			Value: match[3], Commented: match[1] != "", Number: index + 1,
		}
	}
	// A parser that silently stopped matching would make every assertion below
	// vacuous: an empty environment composes nothing and would look like a
	// configuration failure, but a near-empty one composes the code defaults and
	// would look like a pass.
	if len(shipped) < 80 {
		t.Fatalf("parsed only %d assignments out of .env.example; the file and "+
			"this parser have diverged, so nothing below is reading the shipped "+
			"configuration", len(shipped))
	}
	return shipped
}

// installEnvExample puts the shipped file into the process environment the way
// a dotenv loader would, then overlays exactly what the operator supplies.
//
// The distinction that matters is absent versus empty. go-envconfig applies a
// struct-tag default only when the variable is NOT FOUND; a variable present
// and empty suppresses it. So a commented line has to be unset, or this test
// would compose a deployment with every default blanked out — which is not the
// deployment the file describes.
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
			// t.Setenv first so the pre-existing value is restored afterwards;
			// Unsetenv is what actually clears it. Clearing every documented
			// name is also what stops a stray variable in the developer's own
			// shell from supplying something the file does not.
			t.Setenv(name, "")
			_ = os.Unsetenv(name)
		default:
			t.Setenv(name, line.Value)
		}
	}
}

// TestShippedEnvExampleComposesTheDeploymentItDescribes drives the real
// envconfig → Init → Provision path from .env.example's own values.
//
// TestEveryEnvironmentVariableIsDocumented checks one direction only — that
// every variable the code reads appears in the file. Nothing checked that the
// configuration the file actually ships can start, and it could not: the file
// presented EVM_CANONICAL_TERMINAL_VERIFIER as a commented default when the
// code has no default and refuses an empty selection, and it presented a single
// hardcoded mainnet URL as ETHEREUM_NODE_URL's default when the code has no
// default at all and the file ships MODE=testnet. An operator who did exactly
// what the file says — uncomment the mnemonic, fill in the values marked
// required — got a process that would not start, with nothing in the file to
// tell them so in advance.
//
// The test supplies only what the file asks an operator for, and every name it
// supplies is checked against the file first, so a value that stops being asked
// for fails here rather than quietly propping the composition up.
func TestShippedEnvExampleComposesTheDeploymentItDescribes(t *testing.T) {
	shipped := readEnvExample(t)

	// Category 1: the names the file leaves uncommented and empty. That is its
	// own convention for "no default exists; supply your own", and it is how a
	// real operator meets an API key or a node endpoint.
	operatorSupplied := map[string]string{
		"API_AUTH_KEYS_JSON":  compositionTestAPIKeys(),
		"API_CURSOR_HMAC_KEY": compositionTestCursorKey(t),
		"ETHERSCAN_API_KEY":   "env-example-composition-key",
		"ETHEREUM_NODE_URL":   envExampleEVMNode(t),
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

	// Category 2: infrastructure this test replaces with a stub. Faking a node
	// or an indexer is legitimate; faking configuration would defeat the point,
	// so this set stays as small as the network calls demand.
	fakedInfrastructure := map[string]string{
		"DATABASE_DSN": testutil.PostgresRoleDSN(
			t, testutil.NewPostgresDB(t), testutil.PostgresRuntimeRole),
		"ETHERSCAN_BASE_URL": envExampleEVMIndexer(t),
	}
	for _, name := range sortedNames(fakedInfrastructure) {
		if _, present := shipped[name]; !present {
			t.Fatalf("%s is not in .env.example, so this test is standing in for an "+
				"endpoint the shipped configuration never mentions", name)
		}
	}

	// Category 3: the one thing the file tells the operator to uncomment. A
	// built-in chain is enabled by its mnemonic and by nothing else, so this is
	// what turns the file from a description into a deployment.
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

	// Composing is not the claim; the claim is that the shape the file presents
	// is the shape that results. The file enables exactly one built-in chain
	// here, and its canonical runtime is on by default.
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

	// A deployment that composes and schedules nothing ingests nothing, and the
	// two are indistinguishable from outside the process.
	if err := application.StartTasks(); err != nil {
		t.Fatalf("StartTasks failed on the shipped configuration: %v", err)
	}
	if len(application.Scheduler.Jobs()) == 0 {
		t.Fatal("the shipped configuration scheduled no background work, so the " +
			"canonical ingestion the file says is on by default is not running")
	}

	// The capability the file's shape implies: deposits. DEPOSIT_WALLET_WORKER
	// is on by default, so POST /wallets must be able to allocate on the network
	// the mnemonic enabled — a chain that composed without an address type
	// accepts no allocation command at all.
	if application.DepositWalletAllocationTask == nil {
		t.Fatal("no deposit-wallet allocation task composed, though " +
			"DEPOSIT_WALLET_WORKER_ENABLED defaults to true")
	}
	// The switch is the only thing the environment sets on this worker; its
	// cadence and attempt budget are resolved from the package defaults. A task
	// composed from the loaded value instead would carry a zero cycle and a
	// zero timeout, and every allocation attempt would be cancelled at once.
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

	// And the merchant-facing store the router hands every command to, which is
	// the last thing between a composed App and a serving deployment.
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

// envExampleSepoliaChainID is the network MODE=testnet selects for the built-in
// Ethereum configuration. Admission refuses a node whose eth_chainId disagrees,
// which is exactly what the file's own commented default endpoint — a mainnet
// URL — would have produced.
const envExampleSepoliaChainID = 11155111

const envExampleNodeHead = int64(100)

// envExampleHeader builds a real header, because the canonical source derives a
// block's hash from the header rather than trusting the node's `hash` field.
// The boundary verifier then asks the indexer to confirm that same hash, so an
// invented one would never match.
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
		// Fixed rather than time.Now(): the node and the indexer have to agree on
		// the hash, and a header whose timestamp moves has two of them.
		Time: 1_700_000_000, Extra: []byte{}, BaseFee: big.NewInt(7),
	}
}

// envExampleEVMNode answers the reads a canonical EVM startup makes: the
// chain-id admission probe and the finality preflight that precedes the frozen
// checkpoint.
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
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": request.ID, "result": result,
		})
	}))
	t.Cleanup(node.Close)
	return node.URL
}

// envExampleRequestedHeight resolves the block a request names. Every finality
// tag resolves to the head: this fixture is about whether the shipped
// configuration composes, not about the distance between safe and latest.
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

// envExampleEVMIndexer stands in for Etherscan v2, which the shipped
// configuration reaches through ETHERSCAN_BASE_URL. Provision asks it to prove
// it holds the frozen boundary block before any history stream is called
// terminal, so without a stub this test would call the real api.etherscan.io.
func envExampleEVMIndexer(t *testing.T) string {
	t.Helper()
	indexer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		if query.Get("module") != "proxy" {
			// Etherscan's empty answer. An address with no history is the case
			// worth composing against: finding nothing and never running look
			// identical from outside.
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
		// Etherscan V2 is one endpoint per chain id, and answering from the
		// wrong chain's history is precisely what the boundary verifier exists
		// to catch, so the stub honours the parameter the real one keys on.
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
