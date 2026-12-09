package app

import (
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
)

// A restart's last read of a network's node is of the block its scanner stopped at: a node that stops answering
// there composes after that read's bound, and one that stops a read earlier is left out.
func TestARestartComposesANetworkWhoseNodeStopsAnsweringAtItsLastRead(t *testing.T) {
	chainBound, readBound := composeAttemptTimeout, scan.ProvisionReadTimeout
	t.Cleanup(func() { composeAttemptTimeout, scan.ProvisionReadTimeout = chainBound, readBound })
	composeAttemptTimeout, scan.ProvisionReadTimeout = 20*time.Second, time.Second
	admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	fixture := newDynamicEVMFixture(t, admin, healthyEVMChainID, lateEVMChainID)
	handler := evmTestHandler(t, lateEVMChainID, fixture.heads[lateEVMChainID])
	boot := func(answers int64) (*App, int64, time.Duration) {
		t.Helper()
		url, asked, _ := stopsAnsweringAfter(t, handler, answers)
		t.Setenv(fmt.Sprintf("APP_%d_RPC_URL", lateEVMChainID), url+"/rpc-path-secret?key=query-secret")
		started := time.Now()
		application := composeApp(t)
		took := time.Since(started)
		for _, chain := range application.Chains {
			closeChain(chain)
		}
		return application, asked.Load(), took
	}
	if first, _, _ := boot(math.MaxInt64); len(first.ChainFailures) != 0 {
		t.Fatalf("the first start left out %v", first.ChainFailures)
	}
	_, reads, _ := boot(math.MaxInt64)

	restarted, asked, took := boot(reads - 1)
	if asked != reads || took < scan.ProvisionReadTimeout {
		t.Fatalf("asked %d of a healthy restart's %d reads in %s: the stop missed the last read", asked, reads, took)
	}
	if len(restarted.ChainFailures) != 0 {
		t.Fatalf("a node silent only at the restart's last read left out %v", restarted.ChainFailures)
	}
	ids := chains.EnabledBlockchainIDs([]chains.Chain{composedChain(t, restarted, evmChainName)})
	if !slices.Contains(ids, evmNetworkID(lateEVMChainID)) {
		t.Fatalf("EVM runs %v after the restart, without eip155:%d", ids, lateEVMChainID)
	}

	earlier, _, _ := boot(reads - 2)
	requireOnlyFailure(t, earlier, evmChainName, fmt.Sprintf("network eip155:%d", lateEVMChainID))
}
