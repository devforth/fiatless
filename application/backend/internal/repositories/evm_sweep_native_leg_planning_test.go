package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	"fiatless/internal/models"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
)

type fakeNativePlanningNode struct {
	chainID     *big.Int
	header      *types.Header
	gasEstimate uint64
	gasPrice    *big.Int
	tip         *big.Int
	accountCode map[common.Address][]byte

	chainErr    error
	headerErr   error
	estimateErr error
	gasPriceErr error
	tipErr      error
	codeErr     error

	chainCalls     int
	headerCalls    int
	estimateCalls  int
	gasPriceCalls  int
	tipCalls       int
	codeAddresses  []common.Address
	codeHashes     []common.Hash
	estimatedCall  ethereum.CallMsg
	headerHash     common.Hash
	headerPosition int64
	estimateHash   common.Hash
}

func (node *fakeNativePlanningNode) CodeAtCanonicalHash(
	_ context.Context,
	account common.Address,
	hash common.Hash,
) ([]byte, error) {
	node.codeAddresses = append(node.codeAddresses, account)
	node.codeHashes = append(node.codeHashes, hash)
	if node.codeErr != nil {
		return nil, node.codeErr
	}
	code := node.accountCode[account]
	if code == nil {
		return []byte{}, nil
	}
	return append([]byte(nil), code...), nil
}

func (node *fakeNativePlanningNode) ChainID(context.Context) (*big.Int, error) {
	node.chainCalls++
	if node.chainErr != nil {
		return nil, node.chainErr
	}
	if node.chainID == nil {
		return nil, nil
	}
	return new(big.Int).Set(node.chainID), nil
}

func (node *fakeNativePlanningNode) CanonicalHeaderAtHash(
	_ context.Context,
	hash common.Hash,
	expectedPosition int64,
) (int64, *big.Int, error) {
	node.headerCalls++
	node.headerHash = hash
	node.headerPosition = expectedPosition
	if node.headerErr != nil {
		return 0, nil, node.headerErr
	}
	if node.header == nil || node.header.Number == nil || !node.header.Number.IsInt64() {
		return 0, nil, errors.New("invalid fake canonical header")
	}
	if node.header.BaseFee == nil {
		return node.header.Number.Int64(), nil, nil
	}
	return node.header.Number.Int64(), new(big.Int).Set(node.header.BaseFee), nil
}

func (node *fakeNativePlanningNode) EstimateGasAtCanonicalHash(
	_ context.Context,
	call ethereum.CallMsg,
	hash common.Hash,
) (uint64, error) {
	node.estimateCalls++
	node.estimatedCall = call
	node.estimateHash = hash
	if call.To != nil {
		to := *call.To
		node.estimatedCall.To = &to
	}
	if call.Value != nil {
		node.estimatedCall.Value = new(big.Int).Set(call.Value)
	}
	if node.estimateErr != nil {
		return 0, node.estimateErr
	}
	return node.gasEstimate, nil
}

func (node *fakeNativePlanningNode) SuggestGasPrice(context.Context) (*big.Int, error) {
	node.gasPriceCalls++
	if node.gasPriceErr != nil {
		return nil, node.gasPriceErr
	}
	if node.gasPrice == nil {
		return nil, nil
	}
	return new(big.Int).Set(node.gasPrice), nil
}

func (node *fakeNativePlanningNode) SuggestGasTipCap(context.Context) (*big.Int, error) {
	node.tipCalls++
	if node.tipErr != nil {
		return nil, node.tipErr
	}
	if node.tip == nil {
		return nil, nil
	}
	return new(big.Int).Set(node.tip), nil
}

func TestEVMSweepNativeLegPlanningUsesLowerCeilingAndPersistsEvidence(t *testing.T) {
	fixture := newNativeObservationFixture(t, "2")
	nodeCeiling := big.NewInt(1_500_000_000_000_000_000)
	observation := observeNativePlanningBalance(t, fixture, nodeCeiling)
	planningNode := &fakeNativePlanningNode{
		chainID:     big.NewInt(8453),
		header:      &types.Header{Number: big.NewInt(fixture.block.Position)},
		gasEstimate: 21_000,
		gasPrice:    big.NewInt(2),
	}

	planned, replayed, err := fixture.store.PlanNativeLeg(
		context.Background(), fixture.item.ID, observation.ID,
		nativePlanningNetwork(t, fixture, "primary-fee-rpc", planningNode),
	)
	if err != nil || replayed {
		t.Fatalf("first native leg plan = replayed:%t err:%v", replayed, err)
	}

	minimum := big.NewInt(10_000_000_000_000_000)
	maximumFee := big.NewInt(42_000)
	wantAmount := new(big.Int).Sub(new(big.Int).Set(nodeCeiling), maximumFee)
	if planned.Outcome != models.EVMSweepNativePlanOutcomeTransfer ||
		planned.EVMSweepItemID != fixture.item.ID ||
		planned.BalanceObservationID != observation.ID ||
		planned.BlockchainID != fixture.asset.BlockchainID ||
		planned.ChainAssetID != fixture.asset.NativeAssetID ||
		planned.SourceAddress != fixture.item.SourceAddress ||
		planned.DestinationAddress != sweepTreasuryAddress ||
		(planned.EIP155ChainID == nil || *planned.EIP155ChainID != 8453) || planned.SweepPolicyDigest == "" ||
		planned.BalanceCeilingAtomic.Coefficient().Cmp(nodeCeiling) != 0 ||
		planned.MinimumSweepAmountAtomic.Coefficient().Cmp(minimum) != 0 ||
		!planned.RetainAmountAtomic.IsZero() || planned.FeePolicy != "normal" ||
		planned.FeeMode != models.EVMSweepFeeModeLegacy ||
		planned.FeeProvider != "primary-fee-rpc" ||
		planned.FeePolicyDigest == "" ||
		planned.FeeObservedBlockPosition != fixture.block.Position ||
		planned.FeeObservedBlockHash != observation.BlockHash ||
		!planned.FeeObservedBaseFeeAtomic.IsZero() || planned.GasLimit != 21_000 ||
		planned.LegacyGasPriceAtomic.Coefficient().Cmp(big.NewInt(2)) != 0 ||
		!planned.MaxPriorityFeeAtomic.IsZero() || !planned.MaxFeePerGasAtomic.IsZero() ||
		planned.MaximumFeeAtomic.Coefficient().Cmp(maximumFee) != 0 ||
		planned.AmountAtomic.Coefficient().Cmp(wantAmount) != 0 || planned.PlannedAt.IsZero() {
		t.Fatalf("persisted native plan = %+v", planned)
	}
	if planningNode.chainCalls != 1 || planningNode.headerCalls != 1 ||
		planningNode.estimateCalls != 1 || planningNode.gasPriceCalls != 1 ||
		planningNode.tipCalls != 0 {
		t.Fatalf("native planning RPC calls = chain:%d header:%d estimate:%d price:%d tip:%d",
			planningNode.chainCalls, planningNode.headerCalls, planningNode.estimateCalls,
			planningNode.gasPriceCalls, planningNode.tipCalls)
	}
	if planningNode.headerHash != common.HexToHash(observation.BlockHash) {
		t.Fatalf("native planning header hash = %s, want %s",
			planningNode.headerHash, observation.BlockHash)
	}
	if planningNode.estimateHash != common.HexToHash(observation.BlockHash) {
		t.Fatalf("native planning gas hash = %s, want %s",
			planningNode.estimateHash, observation.BlockHash)
	}
	if planningNode.headerPosition != observation.BlockPosition {
		t.Fatalf("native planning header position = %d, want %d",
			planningNode.headerPosition, observation.BlockPosition)
	}
	probe := planningNode.estimatedCall
	if probe.From != common.HexToAddress(fixture.item.SourceAddress) || probe.To == nil ||
		*probe.To != common.HexToAddress(sweepTreasuryAddress) || probe.Value == nil ||
		probe.Value.Cmp(big.NewInt(1)) != 0 || len(probe.Data) != 0 {
		t.Fatalf("native planning probe = %+v", probe)
	}

	var persisted models.EVMSweepNativePlan
	if err := fixture.db.Where("evm_sweep_item_id = ?", fixture.item.ID).
		Take(&persisted).Error; err != nil || persisted.ID != planned.ID {
		t.Fatalf("load persisted native plan = %+v err:%v", persisted, err)
	}
	var item models.EVMSweepItem
	if err := fixture.db.First(&item, "id = ?", fixture.item.ID).Error; err != nil {
		t.Fatal(err)
	}
	if item.Status != models.EVMSweepItemStatusQueued || item.SkipReasonCode != nil {
		t.Fatalf("native transfer released source lane: %+v", item)
	}

	// A DIFFERENT asset at the same address is enrolled, not written off.
	//
	// This asserted the opposite until migration 71, and that was the defect:
	// uq_evm_sweep_items_active_lane carried no asset, so whichever session
	// enrolled an address first took it and every other asset's session recorded
	// a TERMINAL `address_lane_busy` skip for the whole round. The two assets
	// still may not SIGN concurrently — that exclusion is the fee hold's, and it
	// releases when the hold does — but they are both in the round now.
	tokenSession := newQueuedSweepSessionForAsset(
		t, fixture.db, fixture.asset, fixture.asset.TokenAssetID,
	)
	lease, err := fixture.store.ClaimPlanningForNetworks(
		context.Background(), "native-leg-lane-check", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil {
		t.Fatal(err)
	}
	page, err := fixture.store.AdvancePlanningPage(context.Background(), *lease, 10)
	if err != nil || !page.Completed || page.Enrolled != 1 || page.Skipped != 0 {
		t.Fatalf("native leg lane contender page = %+v err:%v", page, err)
	}
	var contender models.EVMSweepItem
	if err := fixture.db.Where("session_id = ?", tokenSession.ID).Take(&contender).Error; err != nil {
		t.Fatal(err)
	}
	if contender.Status != models.EVMSweepItemStatusQueued ||
		contender.SkipReasonCode != nil {
		t.Fatalf("native leg lane contender = %+v, want queued with no reason",
			contender)
	}
}

func TestEVMSweepNativeLegPlanningSkipsZeroAndThresholdEqualityWithoutRPC(t *testing.T) {
	tests := []struct {
		name        string
		confirmed   string
		node        *big.Int
		makeZero    bool
		wantOutcome models.EVMSweepNativePlanOutcome
	}{
		{
			name: "zero lower ceiling", confirmed: "1",
			node: big.NewInt(1_000_000_000_000_000_000), makeZero: true,
			wantOutcome: models.EVMSweepNativePlanOutcomeZeroBalance,
		},
		{
			name: "threshold equality", confirmed: "0.01",
			node:        big.NewInt(10_000_000_000_000_000),
			wantOutcome: models.EVMSweepNativePlanOutcomeBelowThreshold,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newNativeObservationFixture(t, test.confirmed)
			if test.makeZero {
				seedConfirmedNativeObservationEffect(
					t, fixture.db, fixture.asset, fixture.wallet, fixture.block,
					fixture.policyID, "-1", models.ChainEventSourceNode,
					models.ChainEffectKindBalanceDelta, true,
				)
			}
			observation := observeNativePlanningBalance(t, fixture, test.node)
			planningNode := &fakeNativePlanningNode{}
			planned, replayed, err := fixture.store.PlanNativeLeg(
				context.Background(), fixture.item.ID, observation.ID,
				nativePlanningNetwork(t, fixture, "unused-fee-rpc", planningNode),
			)
			if err != nil || replayed || planned.Outcome != test.wantOutcome ||
				!planned.AmountAtomic.IsZero() || planned.FeeMode != models.EVMSweepFeeModeNone ||
				!planned.MaximumFeeAtomic.IsZero() {
				t.Fatalf("native skip plan = %+v replayed:%t err:%v", planned, replayed, err)
			}
			if planningNode.chainCalls != 0 || planningNode.headerCalls != 0 ||
				planningNode.estimateCalls != 0 || planningNode.gasPriceCalls != 0 ||
				planningNode.tipCalls != 0 {
				t.Fatalf("safe skip called RPC = %+v", planningNode)
			}
			assertNativePlanningLaneReleased(t, fixture, string(test.wantOutcome))
		})
	}
}

func TestEVMSweepNativeLegPlanningPostFeeBelowThreshold(t *testing.T) {
	fixture := newNativeObservationFixture(t, "0.010000000000042")
	ceiling := big.NewInt(10_000_000_000_042_000)
	observation := observeNativePlanningBalance(t, fixture, ceiling)
	planningNode := &fakeNativePlanningNode{
		chainID: big.NewInt(8453), header: &types.Header{Number: big.NewInt(fixture.block.Position)},
		gasEstimate: 21_000, gasPrice: big.NewInt(2),
	}
	planned, replayed, err := fixture.store.PlanNativeLeg(
		context.Background(), fixture.item.ID, observation.ID,
		nativePlanningNetwork(t, fixture, "threshold-fee-rpc", planningNode),
	)
	if err != nil || replayed || planned.Outcome != models.EVMSweepNativePlanOutcomeBelowThreshold ||
		planned.FeeMode != models.EVMSweepFeeModeLegacy ||
		planned.MaximumFeeAtomic.Coefficient().Cmp(big.NewInt(42_000)) != 0 ||
		!planned.AmountAtomic.IsZero() {
		t.Fatalf("post-fee threshold plan = %+v replayed:%t err:%v", planned, replayed, err)
	}
	if planningNode.chainCalls != 1 || planningNode.headerCalls != 1 ||
		planningNode.estimateCalls != 1 || planningNode.gasPriceCalls != 1 {
		t.Fatalf("post-fee threshold RPC calls = %+v", planningNode)
	}
}

func TestEVMSweepNativeLegPlanningReplays(t *testing.T) {
	fixture := newNativeObservationFixture(t, "1")
	observation := observeNativePlanningBalance(
		t, fixture, big.NewInt(2_000_000_000_000_000_000),
	)
	firstNode := &fakeNativePlanningNode{
		chainID: big.NewInt(8453), header: &types.Header{Number: big.NewInt(fixture.block.Position)},
		gasEstimate: 21_000, gasPrice: big.NewInt(2),
	}
	first, replayed, err := fixture.store.PlanNativeLeg(
		context.Background(), fixture.item.ID, observation.ID,
		nativePlanningNetwork(t, fixture, "primary-fee-rpc", firstNode),
	)
	if err != nil || replayed {
		t.Fatalf("first replay fixture plan = replayed:%t err:%v", replayed, err)
	}
	if first.BalanceCeilingAtomic.Coefficient().Cmp(big.NewInt(1_000_000_000_000_000_000)) != 0 {
		t.Fatalf("canonical lower ceiling = %s", first.BalanceCeilingAtomic.String())
	}

	replayNode := &fakeNativePlanningNode{chainID: big.NewInt(8453)}
	second, replayed, err := fixture.store.PlanNativeLeg(
		context.Background(), fixture.item.ID, observation.ID,
		nativePlanningNetwork(t, fixture, "backup-fee-rpc", replayNode),
	)
	if err != nil || !replayed || second.ID != first.ID ||
		second.FeeProvider != "primary-fee-rpc" {
		t.Fatalf("replayed native plan = %+v replayed:%t err:%v", second, replayed, err)
	}
	if replayNode.chainCalls != 1 || len(replayNode.codeAddresses) != 2 ||
		replayNode.headerCalls != 0 ||
		replayNode.estimateCalls != 0 || replayNode.gasPriceCalls != 0 || replayNode.tipCalls != 0 {
		t.Fatalf("native plan replay called provider = %+v", replayNode)
	}
	if count := nativePlanningPlanCount(t, fixture); count != 1 {
		t.Fatalf("native plan replay row count = %d", count)
	}
}

func TestEVMSweepNativeLegPlanningProviderErrorLeavesNoEvidence(t *testing.T) {
	fixture := newNativeObservationFixture(t, "1")
	observation := observeNativePlanningBalance(
		t, fixture, big.NewInt(1_000_000_000_000_000_000),
	)
	providerErr := errors.New("https://user:secret@rpc.example.test failed")
	planningNode := &fakeNativePlanningNode{chainErr: providerErr}
	_, replayed, err := fixture.store.PlanNativeLeg(
		context.Background(), fixture.item.ID, observation.ID,
		nativePlanningNetwork(t, fixture, "failed-fee-rpc", planningNode),
	)
	var rpcErr *evmsweep.NativePlanningRPCError
	if !errors.As(err, &rpcErr) || !errors.Is(err, providerErr) || replayed ||
		err.Error() != "EVM native sweep planning RPC failed" {
		t.Fatalf("native planning provider failure = replayed:%t err:%T %v", replayed, err, err)
	}
	if count := nativePlanningPlanCount(t, fixture); count != 0 {
		t.Fatalf("provider failure persisted %d native plans", count)
	}
	var item models.EVMSweepItem
	if dbErr := fixture.db.First(&item, "id = ?", fixture.item.ID).Error; dbErr != nil {
		t.Fatal(dbErr)
	}
	if item.Status != models.EVMSweepItemStatusQueued || item.SkipReasonCode != nil {
		t.Fatalf("provider failure changed item = %+v", item)
	}
}

func nativePlanningNetwork(
	t *testing.T,
	fixture nativeObservationFixture,
	provider string,
	node evmsweep.NativePlanningRPC,
) evmsweep.NativePlanningNetwork {
	t.Helper()
	policy := evmoutbound.NetworkPolicy{
		GasHeadroomBPS: 10_000, BaseFeeHeadroomBPS: 10_000,
		SlowFeeMultiplierBPS: 10_000, NormalFeeMultiplierBPS: 10_000,
		FastFeeMultiplierBPS: 10_000, MaximumGasLimit: 100_000,
		MaximumFeePerGasAtomic: big.NewInt(1_000),
		MaximumTotalFeeAtomic:  big.NewInt(100_000_000),
	}
	network, err := evmsweep.NewNativePlanningNetwork(
		fixture.asset.BlockchainID, 8453, provider, node, policy,
		models.WithdrawalFeePolicyNormal,
	)
	if err != nil {
		t.Fatalf("create native planning network: %v", err)
	}
	return network
}

func observeNativePlanningBalance(
	t *testing.T,
	fixture nativeObservationFixture,
	nodeBalance *big.Int,
) models.EVMSweepBalanceObservation {
	t.Helper()
	observed, replayed, err := fixture.store.ObserveNativeBalance(
		context.Background(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "balance-rpc", &fakeNativeBalanceNode{
			chainID: big.NewInt(8453), balance: nodeBalance,
			wantHash: common.HexToHash(*fixture.block.BlockHash),
		}),
	)
	if err != nil || replayed {
		t.Fatalf("create native planning observation = replayed:%t err:%v", replayed, err)
	}
	return observed
}

func assertNativePlanningLaneReleased(
	t *testing.T,
	fixture nativeObservationFixture,
	wantReason string,
) {
	t.Helper()
	var skipped models.EVMSweepItem
	if err := fixture.db.First(&skipped, "id = ?", fixture.item.ID).Error; err != nil {
		t.Fatal(err)
	}
	if skipped.Status != models.EVMSweepItemStatusSkipped || skipped.SkipReasonCode == nil ||
		*skipped.SkipReasonCode != wantReason {
		t.Fatalf("native skip item = %+v", skipped)
	}

	tokenSession := newQueuedSweepSessionForAsset(
		t, fixture.db, fixture.asset, fixture.asset.TokenAssetID,
	)
	lease, err := fixture.store.ClaimPlanningForNetworks(
		context.Background(), "native-skip-lane-check", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil {
		t.Fatal(err)
	}
	page, err := fixture.store.AdvancePlanningPage(context.Background(), *lease, 10)
	if err != nil || !page.Completed || page.Enrolled != 1 || page.Skipped != 0 {
		t.Fatalf("released native lane page = %+v err:%v", page, err)
	}
	var contender models.EVMSweepItem
	if err := fixture.db.Where("session_id = ?", tokenSession.ID).Take(&contender).Error; err != nil {
		t.Fatal(err)
	}
	if contender.Status != models.EVMSweepItemStatusQueued || contender.SkipReasonCode != nil {
		t.Fatalf("released native lane contender = %+v", contender)
	}
}

func nativePlanningPlanCount(t *testing.T, fixture nativeObservationFixture) int64 {
	t.Helper()
	var count int64
	if err := fixture.db.Model(&models.EVMSweepNativePlan{}).
		Where("evm_sweep_item_id = ?", fixture.item.ID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}
