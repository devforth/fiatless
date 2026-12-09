package confirmationworker_test

import (
	"errors"
	"maps"
	"strings"
	"testing"

	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	evmruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A fork that arrived while the process was down is rewound by the restarted runtime, not refused.

func composeRestartedEVM(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, node *evmForkNode) *evmruntime.Bundle {
	t.Helper()
	bundle, err := evmruntime.NewBundle(t.Context(), db, []evmruntime.Network{{
		BlockchainID: blockchainID, ChainID: evmLaneChainID,
		NodeProvider: "evm-restart", Node: node,
		State: evmLaneState{},
	}}, evmLaneRuntimeConfig())
	if err != nil {
		t.Fatalf("compose the EVM runtime: %v", err)
	}
	return bundle
}

type restartCheckpoint struct {
	ID     uuid.UUID `gorm:"column:id"`
	Next   int64     `gorm:"column:next_position"`
	Hash   string    `gorm:"column:last_block_hash"`
	Halted bool      `gorm:"column:halted"`
	Reason string    `gorm:"column:halt_reason"`
}

func readRestartCheckpoint(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, stream string) restartCheckpoint {
	t.Helper()
	var checkpoint restartCheckpoint
	if err := db.Raw(`
		SELECT id, next_position, last_block_hash, halted_at IS NOT NULL AS halted,
		       COALESCE(halt_reason, '') AS halt_reason
		  FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?`,
		blockchainID, stream).Scan(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	return checkpoint
}

func scanEVMToTip(t *testing.T, db *gorm.DB, bundle *evmruntime.Bundle, blockchainID uuid.UUID, tip int64) {
	t.Helper()
	for range 40 {
		if readRestartCheckpoint(t, db, blockchainID, "live:evm:canonical:v1").Next == tip+1 {
			return
		}
		runLiveTask(t, bundle.Tasks(), "canonical-evm-live")
	}
	t.Fatalf("the scanner never reached the tip %d: %+v", tip, readRestartCheckpoint(t, db, blockchainID, "live:evm:canonical:v1"))
}

func extendEVMNode(node *evmForkNode, blocks uint64) {
	node.mutex.Lock()
	defer node.mutex.Unlock()
	from := node.head + 1
	node.head += blocks
	node.build(from, node.head, node.headers[from-1].Hash(), 7)
}

// Its checkpoint anchors the tip, 64: the block a routine reorg replaces.
func scanEVMLaneToTheTip(t *testing.T) (*gorm.DB, *evmForkNode, uuid.UUID, *evmruntime.Bundle) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	node := newEVMForkNode(evmLaneChainID, 64)
	blockchainID, _ := seedEVMNetwork(t, db, node, "0x"+strings.Repeat("11", 20))
	// The seeded genesis anchor has no parent; an existing checkpoint's anchor needs one.
	confirmationworker.MustExec(t, db, `UPDATE chain_blocks SET parent_hash = ? WHERE blockchain_id = ? AND position = 0`,
		"0x"+strings.Repeat("00", 32), blockchainID)
	bundle := composeRestartedEVM(t, db, blockchainID, node)
	if err := bundle.Provision(t.Context()); err != nil {
		t.Fatalf("first provisioning: %v", err)
	}
	scanEVMToTip(t, db, bundle, blockchainID, 64)
	if anchor := readRestartCheckpoint(t, db, blockchainID, "live:evm:canonical:v1"); anchor.Hash != node.hashAt(64) {
		t.Fatalf("premise: the checkpoint anchors the tip %s, got %+v", node.hashAt(64), anchor)
	}
	return db, node, blockchainID, bundle
}

func requireOrphaned(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, hash string) {
	t.Helper()
	var status string
	if err := db.Raw(`SELECT status FROM chain_blocks WHERE blockchain_id = ? AND block_hash = ?`,
		blockchainID, hash).Row().Scan(&status); err != nil || status != "orphaned" {
		t.Fatalf("the replaced block %s is %q (%v), want orphaned", hash, status, err)
	}
}

func TestARestartedEVMRuntimeFollowsAForkOfItsAnchoredTip(t *testing.T) {
	t.Parallel()
	for _, restart := range []bool{false, true} {
		name := "a running scanner"
		if restart {
			name = "the fork arrives while the process is down"
		}
		t.Run(name, func(t *testing.T) {
			db, node, blockchainID, bundle := scanEVMLaneToTheTip(t)
			orphan := node.hashAt(64)
			node.fork(64) // block 64 replaced; the node's head is 66 on the new branch
			if restart {
				bundle = composeRestartedEVM(t, db, blockchainID, node)
				if err := bundle.Provision(t.Context()); err != nil {
					t.Fatalf("the restart refused the network after a one-block reorg of its tip: %v", err)
				}
			}
			scanEVMToTip(t, db, bundle, blockchainID, 66)
			if after := readRestartCheckpoint(t, db, blockchainID, "live:evm:canonical:v1"); after.Halted || after.Hash != node.hashAt(66) {
				t.Fatalf("the scanner did not follow the fork: %+v", after)
			}
			requireOrphaned(t, db, blockchainID, orphan)
		})
	}
}

// The reorg of a settled payout's block is projected by the restarted runtime, as by a running one.
func TestARestartedTronRuntimeProjectsTheReorgOfItsAnchoredPayout(t *testing.T) {
	t.Parallel()
	orphan := confirmationworker.SeedSettledTronLane(t, false)
	db := orphan.DB()
	inclusion := readInclusion(t, db, orphan.TransactionID())
	node := newTronForkNode(t, inclusion)
	armTheStreamAtTheFork(t, db, inclusion, "live:tron:canonical:v1")
	network := tronruntime.Network{BlockchainID: inclusion.BlockchainID, Reference: tronruntime.NileReference}
	first, err := tronruntime.New(db, node, network, tronReorgConfig("tron-restart"))
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Provision(t.Context()); err != nil {
		t.Fatalf("premise: the first start provisions: %v", err)
	}

	node.fork() // while the process is down, the anchored tip (the payout's block) is reorged out
	restarted, err := tronruntime.New(db, node, network, tronReorgConfig("tron-restart"))
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Provision(t.Context()); err != nil {
		t.Fatalf("the restart refused Tron after a one-block reorg of its tip: %v", err)
	}
	runLiveTask(t, restarted.Tasks(), "canonical-tron-live")

	assertReverted(t, db, orphan.TransactionID())
	confirmationworker.AssertCanonicalOrphan(t, db, orphan.WithdrawalID(), 1,
		"network_fee,principal", "network_fee,principal")
}

func TestARestartedBitcoinRuntimeRewindsAForkOfItsAnchoredTip(t *testing.T) {
	t.Parallel()
	lane := seedSettledBitcoinLane(t)
	db := lane.db
	network := bitcoinruntime.Network{
		BlockchainID: lane.blockchainID, Reference: bitcoinruntime.SignetReference, TestBlocksWithoutProof: true,
	}
	first, err := bitcoinruntime.New(db, lane.node, network, bitcoinLaneConfig("bitcoin-restart"))
	if err != nil {
		t.Fatal(err)
	}
	inclusion := readInclusion(t, db, lane.transactionID)
	armTheBitcoinStreamAboveTheWithdrawal(t, db, lane.node, inclusion)
	if err := first.Provision(t.Context()); err != nil {
		t.Fatalf("premise: the first start provisions: %v", err)
	}
	const stream = "live:bitcoin:canonical:v1"
	anchor := readRestartCheckpoint(t, db, lane.blockchainID, stream)
	tip := uint64(anchor.Next - 1)

	// While the process is down the anchored tip is replaced, inside MaxReorgDepth 1.
	lane.node.fork(tip, 2)
	restarted, err := bitcoinruntime.New(db, lane.node, network, bitcoinLaneConfig("bitcoin-restart"))
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Provision(t.Context()); err != nil {
		t.Fatalf("the restart refused Bitcoin after a one-block reorg of its tip: %v", err)
	}
	runLiveTask(t, restarted.Tasks(), "canonical-bitcoin-live")

	after := readRestartCheckpoint(t, db, lane.blockchainID, stream)
	if after.Halted || after.Hash != lane.node.hashAt(tip+2) {
		t.Fatalf("the restarted scanner did not follow the fork to %s: %+v", lane.node.hashAt(tip+2), after)
	}
	requireOrphaned(t, db, lane.blockchainID, anchor.Hash)
	confirmationworker.AssertWithdrawalConfirmed(t, db, lane.withdrawalID)
}

// The console's Clear halt on the network, with the row the console writes first.
func clearHaltDoor(t *testing.T, db *gorm.DB, network uuid.UUID, reason string) ops.ConsoleDoor {
	t.Helper()
	return ops.ConsoleDoor{Operator: "operator:console", Reason: reason, ConsoleAuditEventID: testutil.ConsoleAuditEvent(
		t, db, "admin_console.scanners.clear_halt", "blockchain", network.String(), map[string]any{"reason": reason})}
}

// Halted at boot, a network provisions as a running process keeps it, and Clear halt alone resumes it.
func TestAHaltedEVMNetworkComesBackThroughClearHaltWithoutASecondRestart(t *testing.T) {
	t.Parallel()
	db, node, blockchainID, bundle := scanEVMLaneToTheTip(t)
	node.mutex.Lock()
	headers, blocks, head := maps.Clone(node.headers), maps.Clone(node.blocks), node.head
	node.mutex.Unlock()

	// A misbehaving node serves a fork deeper than MaxReorgDepth 8: the scanner halts.
	node.fork(55)
	extendEVMNode(node, 10)
	if err := runLiveTaskExpectingFailure(t, bundle.Tasks(), "canonical-evm-live"); !errors.Is(err, scan.ErrHalted) {
		t.Fatalf("premise: the deep fork should halt the scanner: %v", err)
	}
	halted := readRestartCheckpoint(t, db, blockchainID, "live:evm:canonical:v1")
	if !halted.Halted || halted.Reason != "reorg_depth_exceeded" {
		t.Fatalf("premise: halted on reorg_depth_exceeded: %+v", halted)
	}
	restarted := composeRestartedEVM(t, db, blockchainID, node)
	if err := restarted.Provision(t.Context()); err != nil {
		t.Fatalf("a restart while halted = %v, want the network kept for Clear halt", err)
	}
	if err := runLiveTaskExpectingFailure(t, restarted.Tasks(), "canonical-evm-live"); !errors.Is(err, scan.ErrHalted) {
		t.Fatalf("the restarted scanner on a halted checkpoint = %v, want the halt", err)
	}

	// The node heals and the operator clears the halt; the same process resumes.
	node.mutex.Lock()
	node.headers, node.blocks, node.head = headers, blocks, head
	node.mutex.Unlock()
	extendEVMNode(node, 2)
	if _, err := ops.ClearHalt(t.Context(), db, ops.ClearHaltRequest{
		NetworkID: blockchainID, ConsoleDoor: clearHaltDoor(t, db, blockchainID, "the node served a bogus fork and was replaced"),
	}); err != nil {
		t.Fatalf("Clear halt: %v", err)
	}
	scanEVMToTip(t, db, restarted, blockchainID, 66)
	if after := readRestartCheckpoint(t, db, blockchainID, "live:evm:canonical:v1"); after.Halted || after.Hash != node.hashAt(66) {
		t.Fatalf("the network did not come back: %+v", after)
	}
}
