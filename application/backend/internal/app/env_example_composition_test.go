package app

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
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
	if len(shipped) < 55 {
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
	head := &atomic.Int64{}
	head.Store(100)

	// Uncommented and empty in the file: its convention for "no default, supply your own".
	operatorSupplied := map[string]string{
		"API_AUTH_KEYS_JSON":  compositionTestAPIKeys(),
		"ETHEREUM_NODE_URL":   evmTestNode(t, sepoliaChainID, head),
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
	}
	for _, name := range sortedNames(fakedInfrastructure) {
		if _, present := shipped[name]; !present {
			t.Fatalf("%s is not in .env.example, so this test is standing in for an "+
				"endpoint the shipped configuration never mentions", name)
		}
	}

	// The one line the file says to uncomment: a built-in chain is enabled by its mnemonic alone.
	mnemonic := compositionMnemonic
	if line, present := shipped["ETHEREUM_WALLET_MNEMONIC"]; !present || !line.Commented {
		t.Fatal(".env.example no longer offers ETHEREUM_WALLET_MNEMONIC as a " +
			"commented line to uncomment, which is how it says a built-in chain " +
			"is enabled")
	}

	supplied := map[string]string{"ETHEREUM_WALLET_MNEMONIC": mnemonic}
	maps.Copy(supplied, operatorSupplied)
	maps.Copy(supplied, fakedInfrastructure)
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
	ethereum := chainids.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	if _, ok := application.DepositAddresses[ethereum]; !ok {
		t.Fatalf("the composed deployment cannot create a deposit wallet on the "+
			"network MODE=%s selects for the mnemonic that enabled it; address "+
			"sources: %v", cfg.Mode, application.DepositAddresses)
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
