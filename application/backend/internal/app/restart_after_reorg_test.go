package app

import (
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func canonicalBlockHash(t *testing.T, db *gorm.DB, network uuid.UUID, position int64) string {
	t.Helper()
	var hash string
	if err := db.Raw(`SELECT block_hash FROM chain_blocks WHERE blockchain_id = ? AND position = ? AND status = 'canonical'`,
		network, position).Row().Scan(&hash); err != nil {
		t.Fatalf("read the canonical block %d of %s: %v", position, network, err)
	}
	return hash
}

// Through app.New as the runtime role: a reorg of the anchored tip while the process was down is rewound, not refused.
func TestARestartAfterAReorgOfTheAnchoredTipKeepsTheEVMNetwork(t *testing.T) {
	for _, test := range []struct {
		name  string
		newer int64
	}{
		{name: "the node has no newer block yet", newer: 0},
		{name: "the node has moved on", newer: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
			fixture := newDynamicEVMFixture(t, admin, healthyEVMChainID)
			network, head := evmNetworkID(healthyEVMChainID), fixture.heads[healthyEVMChainID]
			requireScans(t, composeApp(t), admin, head, network)
			tip := nextPosition(t, admin, network) - 1
			orphan := canonicalBlockHash(t, admin, network, tip)

			// While the process is down the anchored tip is replaced; the node and the indexer serve the new branch.
			evmTestForks.Store(healthyEVMChainID, tip)
			t.Cleanup(func() { evmTestForks.Delete(healthyEVMChainID) })
			head.Add(test.newer)

			restarted := composeApp(t)
			requireComposed(t, restarted, "Bitcoin", evmChainName)
			if len(restarted.ChainFailures) != 0 {
				t.Fatalf("the restart left out %v", restarted.ChainFailures)
			}
			live := chainTask(t, restarted, evmChainName, "canonical-evm-live-"+network.String())
			if err := live.Do(t.Context()); err != nil {
				t.Fatalf("scan after the restart as the runtime role: %v", err)
			}
			if next := nextPosition(t, admin, network); next != tip+1+test.newer {
				t.Fatalf("the checkpoint is at %d, want %d on the new branch", next, tip+1+test.newer)
			}
			var status string
			if err := admin.Raw(`SELECT status FROM chain_blocks WHERE blockchain_id = ? AND block_hash = ?`,
				network, orphan).Row().Scan(&status); err != nil || status != "orphaned" {
				t.Fatalf("the replaced block is %q (%v), want orphaned", status, err)
			}
			if replacement := canonicalBlockHash(t, admin, network, tip); replacement == orphan {
				t.Fatalf("block %d is still the replaced one", tip)
			}
			var halted bool
			if err := admin.Raw(`SELECT halted_at IS NOT NULL FROM chain_sync_checkpoints WHERE blockchain_id = ?`,
				network).Row().Scan(&halted); err != nil || halted {
				t.Fatalf("the checkpoint halted = %t (%v)", halted, err)
			}
		})
	}
}

// A restart keeps a halted network as a running process does, so Clear halt resumes it with no second restart.
func TestARestartKeepsAHaltedEVMNetworkForClearHalt(t *testing.T) {
	admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	fixture := newDynamicEVMFixture(t, admin, healthyEVMChainID)
	network, head := evmNetworkID(healthyEVMChainID), fixture.heads[healthyEVMChainID]
	requireScans(t, composeApp(t), admin, head, network)
	execAdmin(t, admin, `UPDATE chain_sync_checkpoints
		   SET halted_at = clock_timestamp(), halt_reason = 'operator investigation', scanner_stale = true, scanner_lag = NULL
		 WHERE blockchain_id = ?`, network)

	restarted := composeApp(t)
	requireComposed(t, restarted, "Bitcoin", evmChainName)
	if len(restarted.ChainFailures) != 0 {
		t.Fatalf("the restart left out %v", restarted.ChainFailures)
	}
	if _, issuing := restarted.DepositAddresses[network]; !issuing {
		t.Fatal("the halted network composed but issues no deposit address")
	}
	live := chainTask(t, restarted, evmChainName, "canonical-evm-live-"+network.String())
	before := nextPosition(t, admin, network)
	head.Add(3)
	if err := live.Do(t.Context()); !errors.Is(err, scan.ErrHalted) {
		t.Fatalf("the halted network's scan = %v, want the scanner's refusal", err)
	}
	if next := nextPosition(t, admin, network); next != before {
		t.Fatalf("a halted checkpoint moved %d -> %d", before, next)
	}

	const reason = "the investigation found nothing wrong"
	event := testutil.ConsoleAuditEvent(t, admin, "admin_console.scanners.clear_halt", "blockchain", network.String(),
		map[string]any{"reason": reason})
	if _, err := ops.ClearHalt(t.Context(), restarted.Repositories.DB, ops.ClearHaltRequest{NetworkID: network,
		ConsoleDoor: ops.ConsoleDoor{Operator: "operator:console", Reason: reason, ConsoleAuditEventID: event}}); err != nil {
		t.Fatalf("clear halt as the runtime role: %v", err)
	}
	if err := live.Do(t.Context()); err != nil {
		t.Fatalf("scan after the halt cleared, no restart: %v", err)
	}
	if next := nextPosition(t, admin, network); next != before+3 {
		t.Fatalf("after the halt cleared the checkpoint went %d -> %d, want its 3 new blocks", before, next)
	}
}
