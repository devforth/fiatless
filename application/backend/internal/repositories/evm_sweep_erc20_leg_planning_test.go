package repositories_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm/clause"
)

type erc20PlanningGasProbe struct {
	call ethereum.CallMsg
	hash common.Hash
}

type erc20PlanningCodeProbe struct {
	address common.Address
	hash    common.Hash
}

type erc20PlanningCallProbe struct {
	call ethereum.CallMsg
	hash common.Hash
}

type fakeERC20PlanningNode struct {
	chainID        *big.Int
	headerPosition int64
	baseFee        *big.Int
	gasEstimates   []uint64
	gasPrice       *big.Int
	tip            *big.Int
	accountCode    map[common.Address][]byte
	callResult     []byte

	chainErr      error
	headerErr     error
	estimateErrAt map[int]error
	gasPriceErr   error
	tipErr        error
	codeErr       error
	codeErrFor    map[common.Address]error
	callErr       error

	chainCalls    int
	headerCalls   int
	estimateCalls int
	gasPriceCalls int
	tipCalls      int
	codeProbes    []erc20PlanningCodeProbe
	callProbes    []erc20PlanningCallProbe
	headerHash    common.Hash
	headerWant    int64
	gasProbes     []erc20PlanningGasProbe

	beforeEstimate func(int)

	// The token leg's second question, its transfer into a fresh address; 0 leaves the allowance alone.
	newHolderGas    uint64
	newHolderErr    error
	newHolderProbes []erc20PlanningGasProbe
}

func (node *fakeERC20PlanningNode) CodeAtCanonicalHash(
	_ context.Context,
	account common.Address,
	hash common.Hash,
) ([]byte, error) {
	node.codeProbes = append(node.codeProbes, erc20PlanningCodeProbe{address: account, hash: hash})
	if node.codeErr != nil {
		return nil, node.codeErr
	}
	if err := node.codeErrFor[account]; err != nil {
		return nil, err
	}
	code := node.accountCode[account]
	if code == nil {
		return []byte{}, nil
	}
	return append([]byte(nil), code...), nil
}

func (node *fakeERC20PlanningNode) CallAtCanonicalHash(
	_ context.Context,
	call ethereum.CallMsg,
	hash common.Hash,
) ([]byte, error) {
	node.callProbes = append(node.callProbes, erc20PlanningCallProbe{
		call: cloneERC20PlanningCall(call), hash: hash,
	})
	if node.callErr != nil {
		return nil, node.callErr
	}
	if node.callResult != nil {
		return append([]byte(nil), node.callResult...), nil
	}
	result := make([]byte, 32)
	result[31] = 1
	return result, nil
}

func (node *fakeERC20PlanningNode) ChainID(context.Context) (*big.Int, error) {
	node.chainCalls++
	if node.chainErr != nil {
		return nil, node.chainErr
	}
	if node.chainID == nil {
		return nil, nil
	}
	return new(big.Int).Set(node.chainID), nil
}

func (node *fakeERC20PlanningNode) CanonicalHeaderAtHash(
	_ context.Context,
	hash common.Hash,
	expectedPosition int64,
) (int64, *big.Int, error) {
	node.headerCalls++
	node.headerHash, node.headerWant = hash, expectedPosition
	if node.headerErr != nil {
		return 0, nil, node.headerErr
	}
	if node.baseFee == nil {
		return node.headerPosition, nil, nil
	}
	return node.headerPosition, new(big.Int).Set(node.baseFee), nil
}

func (node *fakeERC20PlanningNode) EstimateGasAtCanonicalHash(
	_ context.Context,
	call ethereum.CallMsg,
	hash common.Hash,
) (uint64, error) {
	// Answered apart, so each test's own estimates keep their order.
	if len(call.Data) == 68 && common.BytesToAddress(call.Data[16:36]) != common.HexToAddress(sweepTreasuryAddress) {
		node.newHolderProbes = append(node.newHolderProbes,
			erc20PlanningGasProbe{call: cloneERC20PlanningCall(call), hash: hash})
		return node.newHolderGas, node.newHolderErr
	}
	node.estimateCalls++
	probe := erc20PlanningGasProbe{call: cloneERC20PlanningCall(call), hash: hash}
	node.gasProbes = append(node.gasProbes, probe)
	if node.beforeEstimate != nil {
		node.beforeEstimate(node.estimateCalls)
	}
	if err := node.estimateErrAt[node.estimateCalls]; err != nil {
		return 0, err
	}
	if node.estimateCalls > len(node.gasEstimates) {
		return 0, nil
	}
	return node.gasEstimates[node.estimateCalls-1], nil
}

func (node *fakeERC20PlanningNode) SuggestGasPrice(context.Context) (*big.Int, error) {
	node.gasPriceCalls++
	if node.gasPriceErr != nil {
		return nil, node.gasPriceErr
	}
	if node.gasPrice == nil {
		return nil, nil
	}
	return new(big.Int).Set(node.gasPrice), nil
}

func (node *fakeERC20PlanningNode) SuggestGasTipCap(context.Context) (*big.Int, error) {
	node.tipCalls++
	if node.tipErr != nil {
		return nil, node.tipErr
	}
	if node.tip == nil {
		return nil, nil
	}
	return new(big.Int).Set(node.tip), nil
}

func cloneERC20PlanningCall(call ethereum.CallMsg) ethereum.CallMsg {
	cloned := call
	if call.To != nil {
		to := *call.To
		cloned.To = &to
	}
	if call.Value != nil {
		cloned.Value = new(big.Int).Set(call.Value)
	}
	cloned.Data = bytes.Clone(call.Data)
	return cloned
}

func erc20PlanningPolicy() evmoutbound.NetworkPolicy {
	return evmoutbound.NetworkPolicy{
		GasHeadroomBPS: 10_000, BaseFeeHeadroomBPS: 10_000,
		SlowFeeMultiplierBPS: 10_000, NormalFeeMultiplierBPS: 10_000,
		FastFeeMultiplierBPS: 10_000, MaximumGasLimit: 100_000,
		MaximumFeePerGasAtomic: big.NewInt(1_000),
		MaximumTotalFeeAtomic:  big.NewInt(100_000_000),
	}
}

func erc20PlanningNetwork(
	t *testing.T,
	fixture erc20ObservationFixture,
	provider string,
	node evmsweep.ERC20PlanningRPC,
	policy evmoutbound.NetworkPolicy,
) evmsweep.ERC20PlanningNetwork {
	t.Helper()
	network, err := evmsweep.NewERC20PlanningNetwork(
		fixture.asset.BlockchainID, 8453, provider, node, policy,
		models.WithdrawalFeePolicyNormal,
	)
	if err != nil {
		t.Fatalf("create ERC-20 planning network: %v", err)
	}
	return network
}

func observeERC20PlanningBalances(
	t *testing.T,
	fixture erc20ObservationFixture,
	tokenBalance *big.Int,
	nativeBalance *big.Int,
) models.EVMSweepERC20BalanceObservation {
	t.Helper()
	observed, replayed, err := fixture.store.ObserveERC20Balances(
		t.Context(), fixture.item.ID,
		erc20ObservationNetwork(t, fixture, "balance-rpc", &fakeERC20BalanceNode{
			chainID: big.NewInt(8453), tokenBalance: tokenBalance, nativeBalance: nativeBalance,
		}),
	)
	if err != nil || replayed {
		t.Fatalf("create ERC-20 planning observation = replayed:%t err:%v", replayed, err)
	}
	return observed
}

func TestEVMSweepERC20LegPlanningUsesLowerCeilingsAndExactLegacyTransfer(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationFixture(t, "1500.25", "0.0000000000002")
	tokenCeiling := big.NewInt(1_200_000_000)
	nativeCeiling := big.NewInt(180_000)
	observation := observeERC20PlanningBalances(t, fixture, tokenCeiling, nativeCeiling)
	node := &fakeERC20PlanningNode{
		chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
		gasEstimates: []uint64{65_000}, gasPrice: big.NewInt(2),
	}
	policy := erc20PlanningPolicy()

	plan, legs, replayed, err := fixture.store.PlanERC20Legs(
		t.Context(), fixture.item.ID, observation.ID,
		erc20PlanningNetwork(t, fixture, "primary-fee-rpc", node, policy),
	)
	if err != nil || replayed {
		t.Fatalf("first ERC-20 leg plan = replayed:%t err:%v", replayed, err)
	}
	wantDigest, err := evmoutbound.NetworkPolicyDigest(
		policy, models.WithdrawalFeePolicyNormal,
	)
	if err != nil {
		t.Fatal(err)
	}
	// 65,000 plus a write from zero into a treasury a payout emptied, at 2 wei.
	wantFee := big.NewInt(174_200)
	if plan.ID == uuid.Nil || plan.EVMSweepItemID != fixture.item.ID ||
		plan.ERC20BalanceObservationID != observation.ID ||
		plan.BlockchainID != fixture.asset.BlockchainID ||
		plan.TokenChainAssetID != fixture.asset.TokenAssetID ||
		plan.NativeChainAssetID != fixture.asset.NativeAssetID ||
		plan.TokenContractAddress != erc20ObservationContract ||
		plan.SourceAddress != strings.ToLower(*fixture.wallet.Address) ||
		plan.TreasuryAddress != sweepTreasuryAddress || (plan.EIP155ChainID == nil || *plan.EIP155ChainID != 8453) ||
		plan.SweepPolicyDigest == "" ||
		plan.TokenBalanceCeilingAtomic.Coefficient().Cmp(tokenCeiling) != 0 ||
		plan.NativeBalanceCeilingAtomic.Coefficient().Cmp(nativeCeiling) != 0 ||
		plan.MinimumSweepAmountAtomic.Coefficient().Cmp(big.NewInt(1_000_000)) != 0 ||
		!plan.RetainAmountAtomic.IsZero() ||
		plan.TokenAmountAtomic.Coefficient().Cmp(tokenCeiling) != 0 ||
		plan.FeePolicy != string(models.WithdrawalFeePolicyNormal) ||
		plan.FeePolicyDigest != wantDigest ||
		plan.Outcome != models.EVMSweepERC20PlanOutcomeTransfer ||
		plan.AggregateMaximumFeeAtomic.Coefficient().Cmp(wantFee) != 0 ||
		plan.PlannedAt.IsZero() {
		t.Fatalf("persisted ERC-20 plan = %+v", plan)
	}
	if len(legs) != 1 {
		t.Fatalf("ERC-20 transfer legs = %d, want 1", len(legs))
	}
	wantData := expectedERC20TransferCalldata(t, sweepTreasuryAddress, tokenCeiling)
	wantCalldataHash := sha256.Sum256(wantData)
	leg := legs[0]
	if leg.ID == uuid.Nil || leg.ERC20PlanID != plan.ID ||
		leg.BlockchainID != plan.BlockchainID || leg.Ordinal != 0 ||
		leg.Kind != models.EVMSweepERC20PlanLegKindTokenTransfer ||
		leg.DependsOnLegID != nil || leg.FromAddress != plan.SourceAddress ||
		leg.ToAddress != erc20ObservationContract || !leg.ValueAtomic.IsZero() ||
		!bytes.Equal(leg.Calldata, wantData) ||
		leg.CalldataDigest != fmt.Sprintf("sha256:%x", wantCalldataHash) ||
		leg.FeeObservedBlockPosition != observation.BlockPosition ||
		leg.FeeObservedBlockHash != observation.BlockHash ||
		!leg.FeeObservedBaseFeeAtomic.IsZero() || leg.FeeProvider != "primary-fee-rpc" ||
		leg.FeeMode != models.EVMSweepFeeModeLegacy || leg.GasLimit != 87_100 ||
		leg.LegacyGasPriceAtomic.Coefficient().Cmp(big.NewInt(2)) != 0 ||
		!leg.MaxPriorityFeeAtomic.IsZero() || !leg.MaxFeePerGasAtomic.IsZero() ||
		leg.MaximumFeeAtomic.Coefficient().Cmp(wantFee) != 0 {
		t.Fatalf("persisted ERC-20 transfer leg = %+v", leg)
	}
	if node.chainCalls != 1 || node.headerCalls != 1 || node.estimateCalls != 1 ||
		node.gasPriceCalls != 1 || node.tipCalls != 0 || len(node.gasProbes) != 1 {
		t.Fatalf("ERC-20 planning RPC calls = %+v", node)
	}
	wantHash := common.HexToHash(observation.BlockHash)
	if node.headerHash != wantHash || node.headerWant != observation.BlockPosition ||
		node.gasProbes[0].hash != wantHash {
		t.Fatalf("ERC-20 canonical selectors = header:%s/%d gas:%s, want %s/%d",
			node.headerHash, node.headerWant, node.gasProbes[0].hash,
			wantHash, observation.BlockPosition)
	}
	probe := node.gasProbes[0].call
	if probe.From != common.HexToAddress(plan.SourceAddress) || probe.To == nil ||
		*probe.To != common.HexToAddress(erc20ObservationContract) ||
		probe.Value == nil || probe.Value.Sign() != 0 || !bytes.Equal(probe.Data, wantData) {
		t.Fatalf("ERC-20 transfer gas probe = %+v", probe)
	}
	assertERC20PlanningCounts(t, fixture, 1, 1)
}

func TestEVMSweepERC20LegPlanningSkipsZeroAndStrictThresholdEqualityWithoutRPC(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		nodeToken   *big.Int
		wantOutcome models.EVMSweepERC20PlanOutcome
	}{
		{name: "zero lower ceiling", nodeToken: new(big.Int), wantOutcome: models.EVMSweepERC20PlanOutcomeZeroBalance},
		{name: "threshold equality", nodeToken: big.NewInt(1_000_000), wantOutcome: models.EVMSweepERC20PlanOutcomeBelowThreshold},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newERC20ObservationFixture(t, "1", "1")
			observation := observeERC20PlanningBalances(
				t, fixture, testCase.nodeToken, big.NewInt(1_000_000_000_000_000_000),
			)
			node := &fakeERC20PlanningNode{chainErr: errors.New("skip must not call RPC")}
			plan, legs, replayed, err := fixture.store.PlanERC20Legs(
				t.Context(), fixture.item.ID, observation.ID,
				erc20PlanningNetwork(t, fixture, "unused-fee-rpc", node, erc20PlanningPolicy()),
			)
			if err != nil || replayed || plan.Outcome != testCase.wantOutcome ||
				!plan.TokenAmountAtomic.IsZero() || plan.FeePolicy != "none" ||
				plan.FeePolicyDigest != "" || !plan.AggregateMaximumFeeAtomic.IsZero() ||
				len(legs) != 0 {
				t.Fatalf("ERC-20 skip plan = %+v legs:%+v replayed:%t err:%v",
					plan, legs, replayed, err)
			}
			assertERC20PlanningNodeUnused(t, node)
			assertERC20PlanningCounts(t, fixture, 1, 0)
			var item models.EVMSweepItem
			if err := fixture.db.First(&item, "id = ?", fixture.item.ID).Error; err != nil {
				t.Fatal(err)
			}
			if item.Status != models.EVMSweepItemStatusSkipped || item.SkipReasonCode == nil ||
				*item.SkipReasonCode != string(testCase.wantOutcome) {
				t.Fatalf("ERC-20 skip item = %+v", item)
			}
		})
	}
}

func TestEVMSweepERC20LegPlanningBuildsExactGasTopUpDependencyWithOneQuote(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationFixture(t, "2", "0.00000000000004")
	observation := observeERC20PlanningBalances(
		t, fixture, big.NewInt(2_000_000), big.NewInt(50_000),
	)
	node := &fakeERC20PlanningNode{
		chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
		gasEstimates: []uint64{65_000, 21_000}, gasPrice: big.NewInt(2),
	}
	plan, legs, replayed, err := fixture.store.PlanERC20Legs(
		t.Context(), fixture.item.ID, observation.ID,
		erc20PlanningNetwork(t, fixture, "dependent-fee-rpc", node, erc20PlanningPolicy()),
	)
	if err != nil || replayed {
		t.Fatalf("dependent ERC-20 plan = replayed:%t err:%v", replayed, err)
	}
	if len(legs) != 2 {
		t.Fatalf("dependent ERC-20 legs = %d, want 2", len(legs))
	}
	wantTokenFee := big.NewInt(174_200)
	wantShortfall := big.NewInt(134_200)
	wantTopUpFee := big.NewInt(42_000)
	wantAggregate := big.NewInt(216_200)
	if plan.NativeBalanceCeilingAtomic.Coefficient().Cmp(big.NewInt(40_000)) != 0 ||
		plan.AggregateMaximumFeeAtomic.Coefficient().Cmp(wantAggregate) != 0 {
		t.Fatalf("dependent ERC-20 plan = %+v", plan)
	}
	topUp, transfer := legs[0], legs[1]
	if topUp.Ordinal != 0 || topUp.Kind != models.EVMSweepERC20PlanLegKindGasTopUp ||
		topUp.DependsOnLegID != nil || topUp.FromAddress != sweepTreasuryAddress ||
		topUp.ToAddress != plan.SourceAddress ||
		topUp.ValueAtomic.Coefficient().Cmp(wantShortfall) != 0 ||
		len(topUp.Calldata) != 0 || topUp.GasLimit != 21_000 ||
		topUp.MaximumFeeAtomic.Coefficient().Cmp(wantTopUpFee) != 0 {
		t.Fatalf("ERC-20 gas top-up leg = %+v", topUp)
	}
	if transfer.Ordinal != 1 ||
		transfer.Kind != models.EVMSweepERC20PlanLegKindTokenTransfer ||
		transfer.DependsOnLegID == nil || *transfer.DependsOnLegID != topUp.ID ||
		transfer.GasLimit != 87_100 ||
		transfer.MaximumFeeAtomic.Coefficient().Cmp(wantTokenFee) != 0 {
		t.Fatalf("dependent ERC-20 transfer leg = %+v", transfer)
	}
	if topUp.FeeProvider != transfer.FeeProvider || topUp.FeeMode != transfer.FeeMode ||
		topUp.LegacyGasPriceAtomic.Cmp(transfer.LegacyGasPriceAtomic) != 0 ||
		topUp.FeeObservedBlockHash != transfer.FeeObservedBlockHash ||
		topUp.FeeObservedBlockPosition != transfer.FeeObservedBlockPosition {
		t.Fatalf("dependent ERC-20 legs did not reuse one quote: %+v / %+v", topUp, transfer)
	}
	if node.chainCalls != 1 || node.headerCalls != 1 || node.estimateCalls != 2 ||
		node.gasPriceCalls != 1 || node.tipCalls != 0 || len(node.gasProbes) != 2 {
		t.Fatalf("dependent ERC-20 RPC calls = %+v", node)
	}
	wantHash := common.HexToHash(observation.BlockHash)
	wantTokenData := expectedERC20TransferCalldata(t, sweepTreasuryAddress, big.NewInt(2_000_000))
	tokenProbe, topUpProbe := node.gasProbes[0], node.gasProbes[1]
	if tokenProbe.hash != wantHash || tokenProbe.call.From != common.HexToAddress(plan.SourceAddress) ||
		tokenProbe.call.To == nil || *tokenProbe.call.To != common.HexToAddress(erc20ObservationContract) ||
		tokenProbe.call.Value == nil || tokenProbe.call.Value.Sign() != 0 ||
		!bytes.Equal(tokenProbe.call.Data, wantTokenData) {
		t.Fatalf("dependent token gas probe = %+v", tokenProbe)
	}
	if topUpProbe.hash != wantHash ||
		topUpProbe.call.From != common.HexToAddress(sweepTreasuryAddress) ||
		topUpProbe.call.To == nil || *topUpProbe.call.To != common.HexToAddress(plan.SourceAddress) ||
		topUpProbe.call.Value == nil || topUpProbe.call.Value.Cmp(wantShortfall) != 0 ||
		len(topUpProbe.call.Data) != 0 {
		t.Fatalf("dependent gas top-up probe = %+v", topUpProbe)
	}
}

func TestEVMSweepERC20LegPlanningReplaysWithoutRPC(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationFixture(t, "2", "1")
	observation := observeERC20PlanningBalances(
		t, fixture, big.NewInt(2_000_000), big.NewInt(1_000_000_000_000_000_000),
	)
	firstNode := &fakeERC20PlanningNode{
		chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
		gasEstimates: []uint64{65_000}, gasPrice: big.NewInt(2),
	}
	policy := erc20PlanningPolicy()
	first, firstLegs, replayed, err := fixture.store.PlanERC20Legs(
		t.Context(), fixture.item.ID, observation.ID,
		erc20PlanningNetwork(t, fixture, "primary-fee-rpc", firstNode, policy),
	)
	if err != nil || replayed || len(firstLegs) != 1 {
		t.Fatalf("initial replay fixture plan = replayed:%t legs:%d err:%v",
			replayed, len(firstLegs), err)
	}

	replayNode := &fakeERC20PlanningNode{chainID: big.NewInt(8453)}
	second, secondLegs, replayed, err := fixture.store.PlanERC20Legs(
		t.Context(), fixture.item.ID, observation.ID,
		erc20PlanningNetwork(t, fixture, "backup-fee-rpc", replayNode, policy),
	)
	if err != nil || !replayed || second.ID != first.ID || len(secondLegs) != 1 ||
		secondLegs[0].ID != firstLegs[0].ID || secondLegs[0].FeeProvider != "primary-fee-rpc" {
		t.Fatalf("replayed ERC-20 plan = %+v legs:%+v replayed:%t err:%v",
			second, secondLegs, replayed, err)
	}
	if replayNode.chainCalls != 1 || len(replayNode.codeProbes) != 2 ||
		len(replayNode.callProbes) != 1 || replayNode.headerCalls != 0 ||
		replayNode.estimateCalls != 0 || replayNode.gasPriceCalls != 0 || replayNode.tipCalls != 0 {
		t.Fatalf("ERC-20 replay admission RPC calls = %+v", replayNode)
	}
	assertERC20PlanningCounts(t, fixture, 1, 1)
}

func TestEVMSweepERC20LegPlanningRedactsRPCFailuresWithoutMutation(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"chain", "header", "gas", "quote", "top-up gas"} {
		t.Run(stage, func(t *testing.T) {
			confirmedNative := "1"
			nodeNative := big.NewInt(1_000_000_000_000_000_000)
			if stage == "top-up gas" {
				confirmedNative = "0.00000000000004"
				nodeNative = big.NewInt(50_000)
			}
			fixture := newERC20ObservationFixture(t, "2", confirmedNative)
			observation := observeERC20PlanningBalances(
				t, fixture, big.NewInt(2_000_000), nodeNative,
			)
			providerErr := errors.New("https://user:secret@rpc.example.test/" + stage)
			node := &fakeERC20PlanningNode{
				chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
				gasEstimates: []uint64{65_000, 21_000}, gasPrice: big.NewInt(2),
			}
			switch stage {
			case "chain":
				node.chainErr = providerErr
			case "header":
				node.headerErr = providerErr
			case "gas":
				node.estimateErrAt = map[int]error{1: providerErr}
			case "quote":
				node.gasPriceErr = providerErr
			case "top-up gas":
				node.estimateErrAt = map[int]error{2: providerErr}
			}
			_, _, replayed, err := fixture.store.PlanERC20Legs(
				t.Context(), fixture.item.ID, observation.ID,
				erc20PlanningNetwork(t, fixture, "failed-fee-rpc", node, erc20PlanningPolicy()),
			)
			var rpcErr *evmsweep.ERC20PlanningRPCError
			if !errors.As(err, &rpcErr) || !errors.Is(err, providerErr) || replayed ||
				err.Error() != "EVM ERC-20 sweep planning RPC failed" ||
				strings.Contains(err.Error(), "secret") {
				t.Fatalf("%s ERC-20 RPC failure = replayed:%t err:%T %v",
					stage, replayed, err, err)
			}
			assertERC20PlanningRejectedWithoutMutation(t, fixture)
		})
	}
}

func TestEVMSweepERC20LegPlanningRejectsNodeIdentityAndHashPosition(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		node func(models.EVMSweepERC20BalanceObservation) *fakeERC20PlanningNode
	}{
		{
			name: "wrong chain",
			node: func(observation models.EVMSweepERC20BalanceObservation) *fakeERC20PlanningNode {
				return &fakeERC20PlanningNode{chainID: big.NewInt(1), headerPosition: observation.BlockPosition}
			},
		},
		{
			name: "different exact-hash position",
			node: func(observation models.EVMSweepERC20BalanceObservation) *fakeERC20PlanningNode {
				return &fakeERC20PlanningNode{
					chainID: big.NewInt(8453), headerPosition: observation.BlockPosition + 1,
				}
			},
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newERC20ObservationFixture(t, "2", "1")
			observation := observeERC20PlanningBalances(
				t, fixture, big.NewInt(2_000_000), big.NewInt(1_000_000_000_000_000_000),
			)
			node := testCase.node(observation)
			_, _, replayed, err := fixture.store.PlanERC20Legs(
				t.Context(), fixture.item.ID, observation.ID,
				erc20PlanningNetwork(t, fixture, "identity-fee-rpc", node, erc20PlanningPolicy()),
			)
			if !errors.Is(err, evmsweep.ErrERC20PlanNode) || replayed {
				t.Fatalf("%s ERC-20 identity result = replayed:%t err:%T %v",
					testCase.name, replayed, err, err)
			}
			assertERC20PlanningRejectedWithoutMutation(t, fixture)
		})
	}
}

func TestEVMSweepERC20LegPlanningRejectsStateDriftDuringRPC(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		mutate  func(*testing.T, erc20ObservationFixture)
		wantErr error
	}{
		{
			name: "confirmed token effect",
			mutate: func(t *testing.T, fixture erc20ObservationFixture) {
				seedERC20ObservationEffect(
					t, fixture, fixture.asset.TokenAssetID, 6, "0.1",
					models.ChainEffectKindBalanceDelta,
				)
			},
			// The block is still canonical: back-pressure, so the lane observes again uncharged.
			wantErr: evmsweep.ErrCheckpointUnavailable,
		},
		{
			name: "checkpoint stale",
			mutate: func(t *testing.T, fixture erc20ObservationFixture) {
				result := fixture.db.Model(&models.ChainSyncCheckpoint{}).
					Where("id = ?", fixture.checkpoint.ID).Update("scanner_stale", true)
				if result.Error != nil || result.RowsAffected != 1 {
					t.Fatalf("stale ERC-20 planning checkpoint: rows=%d err=%v",
						result.RowsAffected, result.Error)
				}
			},
			wantErr: evmsweep.ErrCheckpointUnavailable,
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newERC20ObservationFixture(t, "2", "1")
			observation := observeERC20PlanningBalances(
				t, fixture, big.NewInt(2_000_000), big.NewInt(1_000_000_000_000_000_000),
			)
			node := &fakeERC20PlanningNode{
				chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
				gasEstimates: []uint64{65_000}, gasPrice: big.NewInt(2),
				beforeEstimate: func(call int) {
					if call == 1 {
						testCase.mutate(t, fixture)
					}
				},
			}
			_, _, replayed, err := fixture.store.PlanERC20Legs(
				t.Context(), fixture.item.ID, observation.ID,
				erc20PlanningNetwork(t, fixture, "drift-fee-rpc", node, erc20PlanningPolicy()),
			)
			if !errors.Is(err, testCase.wantErr) || replayed {
				t.Fatalf("%s ERC-20 drift = replayed:%t err:%T %v",
					testCase.name, replayed, err, err)
			}
			assertERC20PlanningRejectedWithoutMutation(t, fixture)
		})
	}
}

func TestEVMSweepERC20LegPlanningRejectsPoisonedPersistedPlanWithoutRPC(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationFixture(t, "2", "1")
	observation := observeERC20PlanningBalances(
		t, fixture, big.NewInt(2_000_000), big.NewInt(1_000_000_000_000_000_000),
	)
	var session models.EVMSweepSession
	if err := fixture.db.First(&session, "id = ?", fixture.item.SessionID).Error; err != nil {
		t.Fatal(err)
	}
	plannedAt := time.Now().UTC().Truncate(time.Microsecond)
	poisoned := models.EVMSweepERC20Plan{
		ID: uuid.New(), EVMSweepItemID: fixture.item.ID,
		ERC20BalanceObservationID: observation.ID, BlockchainID: fixture.asset.BlockchainID,
		TokenChainAssetID:    fixture.asset.TokenAssetID,
		NativeChainAssetID:   fixture.asset.NativeAssetID,
		TokenContractAddress: erc20ObservationContract,
		SourceAddress:        observation.SourceAddress, TreasuryAddress: sweepTreasuryAddress,
		EIP155ChainID: eip155Fence(8453), SweepPolicyDigest: session.SweepPolicyDigest,
		TokenBalanceCeilingAtomic:  testutil.MustParseExactAmount("2000000"),
		NativeBalanceCeilingAtomic: testutil.MustParseExactAmount("1000000000000000000"),
		MinimumSweepAmountAtomic:   testutil.MustParseExactAmount("1000000"),
		RetainAmountAtomic:         ledger.ExactAmount{},
		TokenAmountAtomic:          testutil.MustParseExactAmount("2000000"),
		FeePolicy:                  string(models.WithdrawalFeePolicyNormal),
		FeePolicyDigest:            "sha256:" + strings.Repeat("a", 64),
		Outcome:                    models.EVMSweepERC20PlanOutcomeTransfer,
		AggregateMaximumFeeAtomic:  testutil.MustParseExactAmount("1"),
		PlanGeneration:             1,
		FeeQuoteStartedAt:          &plannedAt,
		PlannedAt:                  plannedAt,
	}
	if err := fixture.db.Omit(clause.Associations).Create(&poisoned).Error; err != nil {
		t.Fatalf("seed poisoned ERC-20 plan: %v", err)
	}
	node := &fakeERC20PlanningNode{chainErr: errors.New("poisoned replay must not call RPC")}
	_, _, replayed, err := fixture.store.PlanERC20Legs(
		t.Context(), fixture.item.ID, observation.ID,
		erc20PlanningNetwork(t, fixture, "poison-check-rpc", node, erc20PlanningPolicy()),
	)
	if !errors.Is(err, evmsweep.ErrERC20PlanConflict) || replayed {
		t.Fatalf("poisoned ERC-20 plan = replayed:%t err:%T %v", replayed, err, err)
	}
	assertERC20PlanningNodeUnused(t, node)
	assertERC20PlanningCounts(t, fixture, 1, 0)
}

func TestERC20PlanningRPCExcludesExecutionAuthority(t *testing.T) {
	t.Parallel()
	rpc := reflect.TypeOf((*evmsweep.ERC20PlanningRPC)(nil)).Elem()
	want := map[string]bool{
		"CallAtCanonicalHash":        true,
		"CanonicalHeaderAtHash":      true,
		"ChainID":                    true,
		"CodeAtCanonicalHash":        true,
		"EstimateGasAtCanonicalHash": true,
		"SuggestGasPrice":            true,
		"SuggestGasTipCap":           true,
	}
	if rpc.NumMethod() != len(want) {
		t.Fatalf("ERC-20 planning RPC method count = %d, want %d", rpc.NumMethod(), len(want))
	}
	for index := range rpc.NumMethod() {
		method := rpc.Method(index)
		if !want[method.Name] {
			t.Fatalf("ERC-20 planning RPC exposes execution authority %q", method.Name)
		}
	}
}

func expectedERC20TransferCalldata(
	t *testing.T,
	destination string,
	amount *big.Int,
) []byte {
	t.Helper()
	address := strings.TrimPrefix(strings.ToLower(destination), "0x")
	raw := "a9059cbb" + strings.Repeat("0", 24) + address +
		hex.EncodeToString(common.LeftPadBytes(amount.Bytes(), 32))
	data, err := hex.DecodeString(raw)
	if err != nil {
		t.Fatalf("decode expected ERC-20 transfer calldata: %v", err)
	}
	return data
}

func assertERC20PlanningNodeUnused(t *testing.T, node *fakeERC20PlanningNode) {
	t.Helper()
	if node.chainCalls != 0 || node.headerCalls != 0 || node.estimateCalls != 0 ||
		node.gasPriceCalls != 0 || node.tipCalls != 0 || len(node.codeProbes) != 0 ||
		len(node.callProbes) != 0 {
		t.Fatalf("ERC-20 planning unexpectedly called RPC = %+v", node)
	}
}

func assertERC20PlanningCounts(
	t *testing.T,
	fixture erc20ObservationFixture,
	wantPlans int64,
	wantLegs int64,
) {
	t.Helper()
	var plans, legs int64
	if err := fixture.db.Model(&models.EVMSweepERC20Plan{}).
		Where("evm_sweep_item_id = ?", fixture.item.ID).Count(&plans).Error; err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Model(&models.EVMSweepERC20PlanLeg{}).
		Joins("JOIN evm_sweep_erc20_plans AS plan ON plan.id = evm_sweep_erc20_plan_legs.erc20_plan_id").
		Where("plan.evm_sweep_item_id = ?", fixture.item.ID).Count(&legs).Error; err != nil {
		t.Fatal(err)
	}
	if plans != wantPlans || legs != wantLegs {
		t.Fatalf("ERC-20 planning plan/leg counts = %d/%d, want %d/%d",
			plans, legs, wantPlans, wantLegs)
	}
}

func assertERC20PlanningRejectedWithoutMutation(t *testing.T, fixture erc20ObservationFixture) {
	t.Helper()
	assertERC20PlanningCounts(t, fixture, 0, 0)
	var item models.EVMSweepItem
	if err := fixture.db.First(&item, "id = ?", fixture.item.ID).Error; err != nil {
		t.Fatal(err)
	}
	if item.Status != models.EVMSweepItemStatusQueued || item.SkipReasonCode != nil {
		t.Fatalf("rejected ERC-20 planning changed item = %+v", item)
	}
}
