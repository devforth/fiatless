package repositories_test

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The GasPriceOracle predeploy as op-geth answers it over eth_call.
type opStackOracle struct {
	l1Fee, operatorFee *big.Int
	err                error
	blocks             []common.Hash
}

func (o *opStackOracle) answer(call ethereum.CallMsg, block common.Hash) ([]byte, bool, error) {
	if call.To == nil || *call.To != chainevm.GasPriceOracleAddress {
		return nil, false, nil
	}
	o.blocks = append(o.blocks, block)
	if o.err != nil {
		return nil, true, o.err
	}
	fee := o.l1Fee
	if bytes.HasPrefix(call.Data, chainevm.OperatorFeeCall(0)[:4]) {
		fee = o.operatorFee
	}
	return common.LeftPadBytes(fee.Bytes(), 32), true, nil
}

type opStackNativePlanningNode struct {
	*fakeNativePlanningNode
	oracle *opStackOracle
}

func (n *opStackNativePlanningNode) CallAtCanonicalHash(
	_ context.Context, call ethereum.CallMsg, block common.Hash,
) ([]byte, error) {
	answer, oracle, err := n.oracle.answer(call, block)
	if !oracle {
		return nil, errors.New("a native plan makes no other call")
	}
	return answer, err
}

type opStackERC20PlanningNode struct {
	*fakeERC20PlanningNode
	oracle *opStackOracle
}

func (n *opStackERC20PlanningNode) CallAtCanonicalHash(
	ctx context.Context, call ethereum.CallMsg, block common.Hash,
) ([]byte, error) {
	if answer, oracle, err := n.oracle.answer(call, block); oracle {
		return answer, err
	}
	return n.fakeERC20PlanningNode.CallAtCanonicalHash(ctx, call, block)
}

func opStackSweepPolicy() evmoutbound.NetworkPolicy {
	return evmoutbound.NetworkPolicy{
		GasHeadroomBPS: 12_000, BaseFeeHeadroomBPS: 15_000,
		SlowFeeMultiplierBPS: 10_000, NormalFeeMultiplierBPS: 20_000,
		FastFeeMultiplierBPS: 30_000, MaximumGasLimit: 100_000,
		MaximumFeePerGasAtomic: big.NewInt(1_000),
		MaximumTotalFeeAtomic:  big.NewInt(100_000_000),
	}
}

func opStackNativePlanning(
	t *testing.T, fixture nativeObservationFixture, oracle *opStackOracle, policy evmoutbound.NetworkPolicy,
) evmsweep.NativePlanningNetwork {
	t.Helper()
	node := &opStackNativePlanningNode{
		fakeNativePlanningNode: &fakeNativePlanningNode{
			chainID: big.NewInt(8453),
			header:  &types.Header{Number: big.NewInt(fixture.block.Position), BaseFee: big.NewInt(100)},
			// 25,200 gas at 150 + 6: 3,931,200 wei.
			gasEstimate: 21_000, tip: big.NewInt(3),
		},
		oracle: oracle,
	}
	network, err := evmsweep.NewNativePlanningNetwork(
		fixture.asset.BlockchainID, 8453, "op-stack-fee-rpc", node, policy, models.WithdrawalFeePolicyNormal)
	if err != nil {
		t.Fatal(err)
	}
	return network.OnOPStack()
}

// The native leg leaves the L1 fee on the deposit address: an OP-stack node refuses a send that cannot pay it.
func TestAnOPStackNativeSweepHoldsItsL1FeeInsideItsMaximum(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	account := createOutboundAccount(t, fixture.db, fixture.asset, fixture.asset.NativeAssetID)
	creditOutboundAccount(t, fixture.db, account, testutil.MustParseExactAmount("1"))
	ceiling := big.NewInt(800_000_000_000_000_000)
	observation := observeNativePlanningBalance(t, fixture, ceiling)
	oracle := &opStackOracle{l1Fee: big.NewInt(1_000_000), operatorFee: big.NewInt(50)}

	var reserved evmsweep.EVMSweepFeeReservation
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		planning, err := evmsweep.NewStore(runtime, sweepPolicySet(t, fixture.asset))
		if err != nil {
			t.Fatal(err)
		}
		reserved, _, err = planning.ReserveLatestNativePlan(t.Context(),
			reserveRequest(fixture.item.ID, observation.ID), opStackNativePlanning(t, fixture, oracle, opStackSweepPolicy()))
		if err != nil || reserved.NativePlanID == nil {
			t.Fatalf("reserve the OP-stack native leg as the lane's role = %+v, %v", reserved, err)
		}
	})
	var planned models.EVMSweepNativePlan
	if err := fixture.db.First(&planned, "id = ?", *reserved.NativePlanID).Error; err != nil {
		t.Fatal(err)
	}
	// (1,000,000 + 50) x 1.5 base fee headroom, beside 3,931,200 of gas.
	rollup, maximum := big.NewInt(1_500_075), big.NewInt(5_431_275)
	if planned.RollupFeeAtomic.Coefficient().Cmp(rollup) != 0 ||
		planned.MaximumFeeAtomic.Coefficient().Cmp(maximum) != 0 ||
		planned.AmountAtomic.Coefficient().Cmp(new(big.Int).Sub(ceiling, maximum)) != 0 {
		t.Fatalf("plan rollup/maximum/amount = %s/%s/%s, want %s/%s and the ceiling less the maximum",
			planned.RollupFeeAtomic, planned.MaximumFeeAtomic, planned.AmountAtomic, rollup, maximum)
	}
	if len(oracle.blocks) != 2 || oracle.blocks[0] != common.HexToHash(observation.BlockHash) ||
		oracle.blocks[1] != oracle.blocks[0] {
		t.Fatalf("the oracle was asked at %v, want getL1Fee and getOperatorFee at the observed block %s",
			oracle.blocks, observation.BlockHash)
	}

	store, err := evmsweep.NewExecutionStore(fixture.db, sweepPolicySet(t, fixture.asset), &preparationResolver{
		signer: sweepFixtureSignerForWallet(t, fixture.db, *fixture.wallet.WalletID),
	})
	if err != nil {
		t.Fatal(err)
	}
	lease, err := store.ClaimPreparation(t.Context(), "op-stack-worker", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID})
	if err != nil {
		t.Fatalf("claim the native leg: %v", err)
	}
	attempt, err := store.PrepareSignedAttempt(t.Context(), *lease, nativeNonceObservation(t, fixture.db, *lease, 0))
	if err != nil {
		t.Fatalf("sign the native leg: %v", err)
	}
	var signed types.Transaction
	if err := signed.UnmarshalBinary(attempt.SignedTransactionBytes()); err != nil {
		t.Fatal(err)
	}
	if gas := new(big.Int).Mul(new(big.Int).SetUint64(signed.Gas()), signed.GasFeeCap()); gas.Int64() != 3_931_200 ||
		signed.Value().Cmp(planned.AmountAtomic.Coefficient()) != 0 {
		t.Fatalf("signed gas %s value %s, want 3931200 of gas sending the planned amount", gas, signed.Value())
	}
}

// Nothing is planned, and so nothing held or signed, while the L1 fee cannot be priced within the ceiling.
func TestAnOPStackSweepWhoseL1FeeCannotBeHeldPlansNothing(t *testing.T) {
	t.Parallel()
	tight := opStackSweepPolicy()
	tight.MaximumTotalFeeAtomic = big.NewInt(4_000_000)
	for _, test := range []struct {
		name   string
		oracle *opStackOracle
		policy evmoutbound.NetworkPolicy
		reason string
	}{
		{name: "an oracle that does not answer", policy: opStackSweepPolicy(),
			oracle: &opStackOracle{err: errors.New("503 service unavailable")}, reason: "503 service unavailable"},
		{name: "gas and L1 fee past the total ceiling", policy: tight,
			oracle: &opStackOracle{l1Fee: big.NewInt(100_000), operatorFee: new(big.Int)},
			reason: "EVM total fee with its L1 data fee exceeds configured ceiling"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newNativeObservationFixture(t, "1")
			observation := observeNativePlanningBalance(t, fixture, big.NewInt(800_000_000_000_000_000))
			_, _, err := fixture.store.PlanNativeLeg(t.Context(), fixture.item.ID, observation.ID,
				opStackNativePlanning(t, fixture, test.oracle, test.policy))
			var rpcErr *evmsweep.NativePlanningRPCError
			if !errors.As(err, &rpcErr) || !strings.Contains(errors.Unwrap(err).Error(), test.reason) {
				t.Fatalf("plan = %v, want a planning refusal naming %q", err, test.reason)
			}
			if got := sweepScalar(t, fixture.db, `SELECT count(*) FROM evm_sweep_native_plans
				WHERE evm_sweep_item_id = ?`, fixture.item.ID); got != 0 {
				t.Fatalf("%d plans persisted without their L1 fee", got)
			}
		})
	}
}

// Each leg's gas and L1 fee stay within the total ceiling, the top-up's as much as the token leg's.
func TestAnOPStackTopUpPastTheTotalCeilingPlansNothing(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationFixture(t, "2", "1")
	observation := observeERC20PlanningBalances(t, fixture, big.NewInt(2_000_000), big.NewInt(0))
	node := &opStackERC20PlanningNode{
		fakeERC20PlanningNode: &fakeERC20PlanningNode{
			chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
			// Under a 131,000 ceiling: the token leg's 42,000 and 1,007 fit, the top-up's 130,000 and 1,007 do not.
			gasEstimates: []uint64{21_000, 65_000}, gasPrice: big.NewInt(2),
		},
		oracle: &opStackOracle{l1Fee: big.NewInt(1_000), operatorFee: big.NewInt(7)},
	}
	policy := erc20PlanningPolicy()
	policy.MaximumTotalFeeAtomic = big.NewInt(131_000)
	_, _, _, err := fixture.store.PlanERC20Legs(t.Context(), fixture.item.ID, observation.ID,
		erc20PlanningNetwork(t, fixture, "op-stack-top-up-rpc", node, policy).OnOPStack())
	var rpcErr *evmsweep.ERC20PlanningRPCError
	if !errors.As(err, &rpcErr) ||
		!strings.Contains(errors.Unwrap(err).Error(), "EVM total fee with its L1 data fee exceeds configured ceiling") {
		t.Fatalf("plan = %v, want the top-up past the total ceiling refused", err)
	}
	if got := sweepScalar(t, fixture.db, `SELECT count(*) FROM evm_sweep_erc20_plans
		WHERE evm_sweep_item_id = ?`, fixture.item.ID); got != 0 {
		t.Fatalf("%d plans persisted past the ceiling", got)
	}
}

// The top-up funds the token leg's L1 fee too, and both legs sign for their gas alone.
func TestAnOPStackERC20SweepTopsUpTheTokenLegsL1Fee(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationFixture(t, "2", "1")
	account := createOutboundAccount(t, fixture.db, fixture.asset, fixture.asset.NativeAssetID)
	creditOutboundAccount(t, fixture.db, account, testutil.MustParseExactAmount("1"))
	observation := observeERC20PlanningBalances(t, fixture, big.NewInt(2_000_000), big.NewInt(0))
	oracle := &opStackOracle{l1Fee: big.NewInt(1_000), operatorFee: big.NewInt(7)}
	node := &opStackERC20PlanningNode{
		fakeERC20PlanningNode: &fakeERC20PlanningNode{
			chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
			gasEstimates: []uint64{65_000, 21_000}, gasPrice: big.NewInt(2),
		},
		oracle: oracle,
	}
	network := erc20PlanningNetwork(t, fixture, "op-stack-two-leg-rpc", node, erc20PlanningPolicy()).OnOPStack()
	var reserved evmsweep.EVMSweepFeeReservation
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		planning, err := evmsweep.NewStore(runtime, sweepPolicySet(t, fixture.asset))
		if err != nil {
			t.Fatal(err)
		}
		reserved, _, err = planning.ReserveLatestERC20Plan(
			t.Context(), reserveRequest(fixture.item.ID, observation.ID), network)
		if err != nil || reserved.ERC20PlanID == nil {
			t.Fatalf("reserve the OP-stack two-leg plan as the lane's role = %+v, %v", reserved, err)
		}
	})

	var legs []models.EVMSweepERC20PlanLeg
	if err := fixture.db.Where("erc20_plan_id = ?", *reserved.ERC20PlanID).Order("ordinal").
		Find(&legs).Error; err != nil || len(legs) != 2 {
		t.Fatalf("legs = %d, %v; want a top-up and a token transfer", len(legs), err)
	}
	// 1,007 of L1 and operator fee on each: 87,100 x 2 (65,000 plus a write from zero) and 21,000 x 2 of gas beside it.
	tokenMaximum, topUpMaximum := big.NewInt(175_207), big.NewInt(43_007)
	topUp, token := legs[0], legs[1]
	if token.RollupFeeAtomic.Coefficient().Int64() != 1_007 || topUp.RollupFeeAtomic.Coefficient().Int64() != 1_007 ||
		token.MaximumFeeAtomic.Coefficient().Cmp(tokenMaximum) != 0 ||
		topUp.MaximumFeeAtomic.Coefficient().Cmp(topUpMaximum) != 0 ||
		topUp.ValueAtomic.Coefficient().Cmp(tokenMaximum) != 0 {
		t.Fatalf("top-up %s value %s, token leg %s: want the top-up to fund the token leg's %s, L1 fee included",
			topUp.MaximumFeeAtomic, topUp.ValueAtomic, token.MaximumFeeAtomic, tokenMaximum)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*)
		  FROM evm_sweep_fee_reservations AS hold
		  JOIN evm_sweep_erc20_plans AS plan ON plan.id = hold.erc20_plan_id
		  JOIN chain_assets AS native ON native.id = hold.native_chain_asset_id
		 WHERE hold.id = ? AND plan.aggregate_maximum_fee_atomic = 218214
		   AND hold.amount * power(10::numeric, native.decimals) = 218214`, reserved.ID); got != 1 {
		t.Fatal("the fee hold is not both legs' maximum, L1 fees included")
	}

	resolver := &roleAwareResolver{
		deposit:  sweepFixtureSignerForWallet(t, fixture.db, *fixture.wallet.WalletID),
		treasury: sweepFixtureTreasurySigner(t),
	}
	store, err := evmsweep.NewExecutionStore(fixture.db, sweepPolicySet(t, fixture.asset), resolver)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := store.ClaimPreparation(t.Context(), "op-stack-worker", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID})
	if err != nil || lease.Kind != "gas_top_up" {
		t.Fatalf("claim the top-up = %+v, %v", lease, err)
	}
	attempt, err := store.PrepareSignedAttempt(t.Context(), *lease, signingNonceObservation(t, fixture.db, *lease, 0))
	if err != nil {
		t.Fatalf("sign the top-up: %v", err)
	}
	var signed types.Transaction
	if err := signed.UnmarshalBinary(attempt.SignedTransactionBytes()); err != nil {
		t.Fatal(err)
	}
	if gas := new(big.Int).Mul(new(big.Int).SetUint64(signed.Gas()), signed.GasPrice()); gas.Int64() != 42_000 ||
		signed.Value().Cmp(tokenMaximum) != 0 {
		t.Fatalf("signed top-up gas %s value %s, want 42000 of gas carrying %s", gas, signed.Value(), tokenMaximum)
	}
}
