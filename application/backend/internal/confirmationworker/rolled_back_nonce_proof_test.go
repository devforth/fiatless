package confirmationworker_test

import (
	"math/big"
	"strings"
	"testing"

	evmruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtime"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The api started again with this EVM_MAX_REORG_DEPTH.
func (lane *consumedNonceLane) followReorgs(t *testing.T, depth uint64) {
	t.Helper()
	config := evmLaneRuntimeConfig()
	config.MaxReorgDepth = depth
	bundle, err := evmruntime.NewBundle(t.Context(), lane.db, []evmruntime.Network{{
		BlockchainID: lane.blockchainID, ChainID: evmLaneChainID, NodeProvider: "evm-consumed-nonce", Node: lane.node,
		State: evmLaneState{},
	}}, config)
	if err != nil {
		t.Fatalf("compose the EVM runtime: %v", err)
	}
	if err := bundle.Provision(t.Context()); err != nil {
		t.Fatalf("provision the EVM runtime: %v", err)
	}
	lane.bundle = bundle
}

func (lane *consumedNonceLane) grow(t *testing.T, through uint64) {
	t.Helper()
	lane.node.forkFrom(lane.node.head+1, through)
}

func (lane *consumedNonceLane) signedBytes(t *testing.T, withdrawalID uuid.UUID) *types.Transaction {
	t.Helper()
	var wire []byte
	if err := lane.db.Raw(`SELECT signed_transaction_bytes FROM signed_transaction_intents WHERE withdrawal_id = ?`,
		withdrawalID).Row().Scan(&wire); err != nil {
		t.Fatal(err)
	}
	var signed types.Transaction
	if err := signed.UnmarshalBinary(wire); err != nil {
		t.Fatal(err)
	}
	return &signed
}

// The next payout claimed and sent, as the payouts' lane does.
func (lane *consumedNonceLane) sendPayout(t *testing.T, assetID uuid.UUID, depth uint64) uuid.UUID {
	t.Helper()
	payout := seedEVMWithdrawal(t, lane.db, lane.blockchainID, assetID)
	testutil.WithPostgresRole(t, lane.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		worker := payoutWorker(t, runtime, lane.blockchainID, lane.payoutNode, lane.signer, depth)
		for range 3 {
			if err := worker.ProcessNext(t.Context()); err != nil {
				t.Fatalf("send the next payout: %v", err)
			}
		}
	})
	return payout
}

func (lane *consumedNonceLane) statusOf(t *testing.T, payout uuid.UUID) (status string) {
	t.Helper()
	if err := lane.db.Raw(`SELECT status FROM withdrawals WHERE id = ?`, payout).Row().Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

// The chain from block 18 becomes another one, without the outside transaction: deeper than the scanner follows, so it
// halts; the operator raises EVM_MAX_REORG_DEPTH and clears the halt, as operate/incidents/halted-scanner says.
func (lane *consumedNonceLane) reorgPastDepth(t *testing.T, raised uint64) {
	t.Helper()
	lane.node.forkFrom(18, 27)
	for range 3 {
		_ = runLiveTaskExpectingFailure(t, lane.bundle.Tasks(), "canonical-evm-live")
	}
	var halt string
	if err := lane.db.Raw(`SELECT COALESCE(halt_reason, 'none') FROM chain_sync_checkpoints WHERE blockchain_id = ?
		AND stream = 'live:evm:canonical:v1'`, lane.blockchainID).Row().Scan(&halt); err != nil ||
		!strings.Contains(halt, "reorg_depth_exceeded") {
		t.Fatalf("premise: the scanner's halt is %q (%v), want reorg_depth_exceeded", halt, err)
	}
	const why = "read on the explorer"
	event := testutil.ConsoleAuditEvent(t, lane.db, "admin_console.scanners.clear_halt", "blockchain",
		lane.blockchainID.String(), map[string]any{"reason": why})
	if _, err := ops.ClearHalt(t.Context(), lane.db, ops.ClearHaltRequest{NetworkID: lane.blockchainID,
		Operator: "operator:console", Reason: why, ConsoleAuditEventID: event}); err != nil {
		t.Fatalf("premise: clear the halt: %v", err)
	}
	lane.followReorgs(t, raised)
	drainTo(t, lane.db, lane.bundle, lane.blockchainID, 28)
	lane.runLanes(t, raised, 3)
}

// Mines the transactions one after the other, each confirmed before the next.
func (lane *consumedNonceLane) land(t *testing.T, depth uint64, transactions ...*types.Transaction) {
	t.Helper()
	for _, transaction := range transactions {
		at := lane.node.head + 1
		lane.grow(t, at+2)
		lane.node.mineTreasuryTransaction(at, transaction)
		drainTo(t, lane.db, lane.bundle, lane.blockchainID, int64(at)+3)
		lane.runLanes(t, depth, 3)
	}
}

// How many of these transactions stand confirmed and successful.
func (lane *consumedNonceLane) standing(t *testing.T, transactions ...*types.Transaction) (paid int) {
	t.Helper()
	for _, transaction := range transactions {
		if landed := landedTx(t, lane.db, lane.blockchainID, transaction.Hash().Hex()); landed.State == "confirmed" &&
			landed.Succeeded == "true" {
			paid++
		}
	}
	return paid
}

// A person failed a payout once an outside transaction held its nonce below every followed reorg, and the merchant paid
// it again. A deeper reorg halts the scanner; the operator raises EVM_MAX_REORG_DEPTH and clears the halt, as
// operate/incidents/halted-scanner says. The outside transaction is gone: the nonce is empty below the second payout.
func TestAPayoutFailedOnAProofADeepReorgTookIsPaidOnce(t *testing.T) {
	t.Parallel()
	lane := seedConsumedNonceLane(t)
	lane.nameTheTreasuryWallet(t)
	var assetID uuid.UUID
	if err := lane.db.Raw(`SELECT chain_asset_id FROM withdrawals WHERE id = ?`, lane.withdrawalID).Row().
		Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	const followed, raised = 2, 12
	lane.followReorgs(t, followed)
	lane.runLanes(t, followed, 2)
	lane.grow(t, 24)
	drainTo(t, lane.db, lane.bundle, lane.blockchainID, 25)
	lane.runLanes(t, followed, 2)
	if _, err := opstest.Fail(t, lane.db, lane.withdrawalID); err != nil {
		t.Fatalf("premise: fail the payout on its sunk proof: %v", err)
	}
	repeat := lane.sendPayout(t, assetID, followed)
	again := lane.signedBytes(t, repeat)
	if status := lane.statusOf(t, repeat); status != "broadcast" || again.Nonce() != 1 {
		t.Fatalf("premise: the merchant's second payout is %s at nonce %d, want sent at 1", status, again.Nonce())
	}

	lane.reorgPastDepth(t, raised)

	if status := lane.statusOf(t, repeat); status != "broadcast" {
		t.Fatalf("premise: the second payout is %s, want still waiting", status)
	}
	// Whoever is first at nonce 0: the fill, or the failed payout's public bytes, which anyone can send. The second
	// payout lands behind it.
	first := lane.payoutTx
	if requested, err := opstest.FillNonceGap(t, lane.db, repeat, 0); err != nil {
		t.Errorf("nonce 0 is empty and the second payout waits on it; Fill empty nonce answers %v", err)
	} else {
		lane.runLanes(t, raised, 1)
		var wire []byte
		if err := lane.db.Raw(`SELECT signed_transaction_bytes FROM evm_nonce_gap_fills WHERE id = ?`, requested.ID).
			Row().Scan(&wire); err != nil {
			t.Fatal(err)
		}
		first = new(types.Transaction)
		if err := first.UnmarshalBinary(wire); err != nil {
			t.Fatal(err)
		}
	}
	lane.land(t, raised, first, again)
	t.Logf("the first payout: %+v; the second: %s", loadReorgedPayout(t, lane.db, lane.withdrawalID, lane.payoutHash),
		lane.statusOf(t, repeat))
	if paid := lane.standing(t, lane.payoutTx, again); paid != 1 {
		t.Errorf("the destination was paid %d times 2.5, want once", paid)
	}
}

// A payout confirmed on the transfer a person sent by hand at nonce 1, after an outside transaction took its nonce 0.
func seedPaidByHandLane(t *testing.T, followed uint64) (consumedNonceLane, *types.Transaction) {
	t.Helper()
	lane := seedConsumedNonceLane(t)
	lane.nameTheTreasuryWallet(t)
	lane.followReorgs(t, followed)
	key, err := crypto.HexToECDSA(strings.Repeat("1", 64))
	if err != nil {
		t.Fatal(err)
	}
	byHand, err := types.SignTx(types.NewTx(&types.LegacyTx{
		Nonce: 1, GasPrice: big.NewInt(2_000_000_000), Gas: 21_000, To: lane.payoutTx.To(), Value: lane.payoutTx.Value(),
	}), types.LatestSignerForChainID(big.NewInt(evmLaneChainID)), key)
	if err != nil {
		t.Fatal(err)
	}
	lane.land(t, followed, byHand)
	lane.grow(t, 26)
	drainTo(t, lane.db, lane.bundle, lane.blockchainID, 27)
	lane.runLanes(t, followed, 2)
	if _, err := opstest.PaidBy(t, lane.db, lane.withdrawalID, strings.ToLower(byHand.Hash().Hex())); err != nil {
		t.Fatalf("premise: confirm the payout on the transfer by hand: %v", err)
	}
	return lane, byHand
}

// A deep reorg takes both, and the next payout waits at nonce 2. The fill takes nonce 0 from the payout's own bytes and
// is refused the transfer's nonce 1, so the customer is paid once.
func TestAFillAfterADeepReorgLeavesThePaymentByHandItsNonce(t *testing.T) {
	t.Parallel()
	const followed, raised = 2, 12
	lane, byHand := seedPaidByHandLane(t, followed)
	var assetID uuid.UUID
	if err := lane.db.Raw(`SELECT chain_asset_id FROM withdrawals WHERE id = ?`, lane.withdrawalID).Row().
		Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	next := lane.sendPayout(t, assetID, followed)
	lane.reorgPastDepth(t, raised)
	_, err := opstest.FillNonceGap(t, lane.db, next, 1)
	opstest.RequireRefusal(t, err, ops.GapFillPaymentReorged, "the fill of the transfer's nonce")
	if _, err := opstest.FillNonceGap(t, lane.db, next, 0); err != nil {
		t.Fatalf("nonce 0 is empty and the payout's own bytes may land at it; Fill empty nonce answers %v", err)
	}
	lane.runLanes(t, raised, 1)
	var wire []byte
	if err := lane.db.Raw(`SELECT signed_transaction_bytes FROM evm_nonce_gap_fills`).Row().Scan(&wire); err != nil {
		t.Fatal(err)
	}
	fill := new(types.Transaction)
	if err := fill.UnmarshalBinary(wire); err != nil {
		t.Fatal(err)
	}
	lane.land(t, raised, fill, byHand, lane.signedBytes(t, next))
	if status := lane.statusOf(t, next); status != "confirmed" || lane.standing(t, byHand) != 1 {
		t.Errorf("the next payout is %s and the transfer by hand stands %d times, want confirmed and once", status,
			lane.standing(t, byHand))
	}
}

// A deep reorg takes both; the payout's own bytes land at 0, and the transfer lands again behind them.
func TestAPayoutPaidByHandWhoseOwnBytesLandAfterADeepReorgIsNamed(t *testing.T) {
	t.Parallel()
	const followed, raised = 2, 12
	lane, byHand := seedPaidByHandLane(t, followed)
	lane.reorgPastDepth(t, raised)
	if status := lane.statusOf(t, lane.withdrawalID); status != "confirmed" || lane.standing(t, byHand) != 0 {
		t.Fatalf("premise: the payout is %s with its transfer standing %d times, want confirmed on a reverted one", status,
			lane.standing(t, byHand))
	}
	lane.land(t, raised, lane.payoutTx, byHand)
	if paid := lane.standing(t, lane.payoutTx, byHand); paid != 2 {
		t.Fatalf("premise: %d of the two transfers stand, want both", paid)
	}
	var incidents int
	if err := lane.db.Raw(`SELECT count(*) FROM treasury_incidents AS named JOIN chain_transactions AS landed
		ON landed.id = named.chain_transaction_id WHERE lower(landed.tx_hash) = lower(?)`, lane.payoutHash).Row().
		Scan(&incidents); err != nil {
		t.Fatal(err)
	}
	if incidents == 0 {
		t.Error("the payout was paid twice, by its own bytes and by hand, and no treasury incident names the second payment")
	}
}
