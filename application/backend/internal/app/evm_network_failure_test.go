package app

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// An added network whose node is down at boot is reported; the process and every other chain run.
func TestADeadAddedEVMNodeLeavesEveryOtherChainRunning(t *testing.T) {
	composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	dead := httptest.NewServer(nil)
	dead.Close()
	t.Setenv("ETHEREUM_WALLET_MNEMONIC", compositionMnemonic)
	t.Setenv("EVM_80003_NODE_URL", dead.URL+"/rpc-path-secret?key=query-secret")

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
		!strings.Contains(reason, "network eip155:80003: the node at EVM_80003_NODE_URL failed its chain id check") {
		t.Fatalf("the recorded failure %s: %q does not name the network and why it is out",
			failure.Chain, reason)
	}
	for _, secret := range []string{"rpc-path-secret", "query-secret"} {
		if strings.Contains(reason, secret) {
			t.Fatalf("the failure /readyz serves unauthenticated leaked %q: %s", secret, reason)
		}
	}

	if err := application.StartTasks(); err != nil {
		t.Fatalf("StartTasks failed while one EVM network was left out: %v", err)
	}
	if len(application.Scheduler.Jobs()) == 0 {
		t.Fatal("nothing was scheduled, so 'every other chain runs' is unproven")
	}
}
