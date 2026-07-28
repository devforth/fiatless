package repositories_test

import (
	"errors"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/models"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
)

type activeNativeReservationEdgeFixture struct {
	fixture     nativeObservationFixture
	node        *fakeNativePlanningNode
	network     evmsweep.NativePlanningNetwork
	request     evmsweep.ReservePlanRequest
	reservation evmsweep.EVMSweepFeeReservation
}

func TestEVMSweepReservationActiveReplayRejectsReservedByConflict(t *testing.T) {
	edge := newActiveNativeReservationEdgeFixture(
		t, uuid.New(), "reservation-edge-owner",
	)
	calls := nativePlanningEdgeRPCCalls(edge.node)
	conflict := edge.request
	conflict.ReservedBy = "different-reservation-edge-owner"

	_, replayed, err := edge.fixture.store.ReserveLatestNativePlan(
		t.Context(), conflict, edge.network,
	)
	if !errors.Is(err, evmsweep.ErrReservationConflict) || replayed {
		t.Fatalf("ReservedBy conflict = replayed:%t err:%v", replayed, err)
	}
	if got := nativePlanningEdgeRPCCalls(edge.node); got != calls {
		t.Fatalf("ReservedBy conflict made RPC calls: before=%d after=%d", calls, got)
	}

	var persisted evmsweep.EVMSweepFeeReservation
	if err := edge.fixture.db.Raw(`
		SELECT * FROM evm_sweep_fee_reservations WHERE id = ?
	`, edge.reservation.ID).Scan(&persisted).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.ID != edge.reservation.ID ||
		persisted.ReservationToken != edge.request.ReservationToken ||
		persisted.ReservedBy != edge.request.ReservedBy ||
		persisted.Status != evmsweep.EVMSweepFeeReservationStatusActive ||
		persisted.TerminalAt != nil {
		t.Fatalf("active reservation changed after ReservedBy conflict = %+v", persisted)
	}
}

func TestEVMSweepReservationReleasedReplayNeedsNoRPC(t *testing.T) {
	edge := newActiveNativeReservationEdgeFixture(
		t, uuid.New(), "released-replay-owner",
	)
	const cancelledBy = "released-replay-canceller"
	if _, replayed, err := edge.fixture.store.CancelBeforeSign(
		t.Context(), edge.fixture.item.SessionID, cancelledBy,
	); err != nil || replayed {
		t.Fatalf("cancel before released replay = replayed:%t err:%v", replayed, err)
	}

	calls := nativePlanningEdgeRPCCalls(edge.node)
	edge.node.chainErr = errors.New("released durable replay must not call RPC")
	released, replayed, err := edge.fixture.store.ReserveLatestNativePlan(
		t.Context(), edge.request, edge.network,
	)
	if err != nil || !replayed || released.ID != edge.reservation.ID ||
		released.Status != evmsweep.EVMSweepFeeReservationStatusReleased ||
		released.ReleaseReasonCode == nil || *released.ReleaseReasonCode != "session_cancelled" ||
		released.ReleasedBy == nil || *released.ReleasedBy != cancelledBy ||
		released.TerminalAt == nil || released.TerminalAt.IsZero() {
		t.Fatalf("released durable replay = %+v replayed:%t err:%v",
			released, replayed, err)
	}
	if got := nativePlanningEdgeRPCCalls(edge.node); got != calls {
		t.Fatalf("released durable replay made RPC calls: before=%d after=%d", calls, got)
	}
}

func TestEVMSweepReservationTokenCollisionIsGlobalAcrossItems(t *testing.T) {
	edge := newActiveNativeReservationEdgeFixture(
		t, uuid.New(), "global-token-native-owner",
	)
	secondWallet := newSweepDepositWallet(t, edge.fixture.db, edge.fixture.asset)
	secondSession := newQueuedSweepSessionForAsset(
		t, edge.fixture.db, edge.fixture.asset, edge.fixture.asset.TokenAssetID,
	)
	lease, err := edge.fixture.store.ClaimPlanningForNetworks(
		t.Context(), "global-token-erc20-planner", time.Minute,
		[]uuid.UUID{edge.fixture.asset.BlockchainID},
	)
	if err != nil || lease == nil || lease.SessionID != secondSession.ID {
		t.Fatalf("claim distinct ERC-20 session = %+v err:%v", lease, err)
	}
	// Both wallets enrol: since migration 71 the active-lane key carries the
	// asset, so the address the native reservation holds is still available to
	// the token asset's own round.
	page, err := edge.fixture.store.AdvancePlanningPage(t.Context(), *lease, 10)
	if err != nil || !page.Completed || page.Enrolled != 2 {
		t.Fatalf("plan distinct ERC-20 item = %+v err:%v", page, err)
	}

	var secondItem models.EVMSweepItem
	if err := edge.fixture.db.Where(
		"session_id = ? AND deposit_wallet_id = ? AND status = 'queued'",
		secondSession.ID, secondWallet.ID,
	).Take(&secondItem).Error; err != nil {
		t.Fatalf("load distinct ERC-20 item: %v", err)
	}
	second := erc20ObservationFixture{
		db: edge.fixture.db, asset: edge.fixture.asset, store: edge.fixture.store,
		item: secondItem, wallet: secondWallet, checkpoint: edge.fixture.checkpoint,
		block: edge.fixture.block, policyID: edge.fixture.policyID,
	}
	seedERC20ObservationEffect(
		t, second, second.asset.TokenAssetID, 6, "2",
		models.ChainEffectKindBalanceDelta,
	)
	seedERC20ObservationEffect(
		t, second, second.asset.NativeAssetID, 18, "1",
		models.ChainEffectKindBalanceDelta,
	)
	observation := observeERC20PlanningBalances(
		t, second, big.NewInt(2_000_000), big.NewInt(1_000_000_000_000_000_000),
	)
	network := erc20PlanningNetwork(
		t, second, "global-token-erc20-rpc", &fakeERC20PlanningNode{
			chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
			gasEstimates: []uint64{65_000}, gasPrice: big.NewInt(2),
		}, erc20PlanningPolicy(),
	)
	request := reserveRequest(secondItem.ID, observation.ID)
	request.ReservationToken = edge.request.ReservationToken
	request.ReservedBy = "global-token-erc20-owner"

	_, replayed, err := edge.fixture.store.ReserveLatestERC20Plan(
		t.Context(), request, network,
	)
	if !errors.Is(err, evmsweep.ErrReservationConflict) || replayed {
		t.Fatalf("global reservation-token collision = replayed:%t err:%v", replayed, err)
	}

	var first evmsweep.EVMSweepFeeReservation
	if err := edge.fixture.db.Raw(`
		SELECT * FROM evm_sweep_fee_reservations WHERE id = ?
	`, edge.reservation.ID).Scan(&first).Error; err != nil {
		t.Fatal(err)
	}
	if first.ID != edge.reservation.ID ||
		first.ReservationToken != edge.request.ReservationToken ||
		first.Status != evmsweep.EVMSweepFeeReservationStatusActive ||
		first.TerminalAt != nil {
		t.Fatalf("first reservation changed after global token collision = %+v", first)
	}
	var secondCount int64
	if err := edge.fixture.db.Raw(`
		SELECT count(*) FROM evm_sweep_fee_reservations WHERE evm_sweep_item_id = ?
	`, secondItem.ID).Scan(&secondCount).Error; err != nil || secondCount != 0 {
		t.Fatalf("distinct item reservations = %d, want 0, err:%v", secondCount, err)
	}
	assertSweepItemStatus(t, edge.fixture.db, secondItem.ID, models.EVMSweepItemStatusQueued)
	assertSweepLanes(
		t, edge.fixture.db, edge.fixture.asset.BlockchainID, edge.fixture.item.ID,
		[]string{edge.fixture.item.SourceAddress},
	)
}

func newActiveNativeReservationEdgeFixture(
	t *testing.T,
	token uuid.UUID,
	reservedBy string,
) activeNativeReservationEdgeFixture {
	t.Helper()
	fixture := newNativeObservationFixture(t, "2")
	fundSweepNativeAccount(t, fixture)
	observation := observeNativePlanningBalance(
		t, fixture, big.NewInt(1_500_000_000_000_000_000),
	)
	node := &fakeNativePlanningNode{
		chainID:     big.NewInt(8453),
		header:      &types.Header{Number: big.NewInt(observation.BlockPosition)},
		gasEstimate: 21_000, gasPrice: big.NewInt(2),
	}
	network := nativePlanningNetwork(t, fixture, "reservation-edge-rpc", node)
	request := evmsweep.ReservePlanRequest{
		ItemID: fixture.item.ID, ObservationID: observation.ID,
		ReservationToken: token, ReservedBy: reservedBy,
	}
	reservation, replayed, err := fixture.store.ReserveLatestNativePlan(
		t.Context(), request, network,
	)
	if err != nil || replayed || reservation.ID == uuid.Nil {
		t.Fatalf("create active native edge reservation = %+v replayed:%t err:%v",
			reservation, replayed, err)
	}
	return activeNativeReservationEdgeFixture{
		fixture: fixture, node: node, network: network,
		request: request, reservation: reservation,
	}
}

func nativePlanningEdgeRPCCalls(node *fakeNativePlanningNode) int {
	return node.chainCalls + node.headerCalls + node.estimateCalls +
		node.gasPriceCalls + node.tipCalls + len(node.codeAddresses)
}
