package evmsweep

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/tronoutbound"
	api_tronpb "fiatless/pkg/proto/tron/api"
	core_tronpb "fiatless/pkg/proto/tron/core"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/proto"
)

// What a real TRC-20 transfer's constant call reports, instead of the fixture's 1 energy.
type feeLimitEnergyNode struct {
	*tronLedgerNode
	energy int64
}

func (n *feeLimitEnergyNode) EstimateEnergyAtHead(context.Context, string, string, []byte) (int64, error) {
	return n.energy, nil
}

const (
	feeLimitTestEnergy = int64(65_000)
	// Mainnet's getDynamicEnergyIncreaseFactor: a busy contract's energy may rise 20% in a maintenance period.
	feeLimitTestIncrease = int64(2_000)
	// 65,000 energy and its 13,000 padding at 420 sun, and 400 bytes at 1000 sun.
	feeLimitTestCeilingSun = (65_000+13_000)*420 + 400*1000
)

// A wallet that holds the TRX its fee needs plans the token transfer alone, at 65,000 energy and a 20% rise.
func (f *tronTRC20SweepFixture) reserveTokenLegAlone(t *testing.T) {
	t.Helper()
	f.node.prices.EnergyIncreaseFactor = feeLimitTestIncrease
	f.worker.planning.node = &feeLimitEnergyNode{tronLedgerNode: f.node, energy: feeLimitTestEnergy}
	f.creditDeposit(t, f.nativeAsset, "40")
	f.node.trx[f.deposit.Address()] = big.NewInt(40_000_000)
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue sessions: %v", err)
	}
	for planned := 0; planned < 2; planned++ {
		lease, err := f.store.ClaimPlanningForNetworks(ctx, "tron-planner", time.Minute, []uuid.UUID{f.blockchainID})
		if err != nil || lease == nil {
			t.Fatalf("claim planning round %d: lease=%v err=%v", planned, lease, err)
		}
		if _, err := f.store.AdvancePlanningPage(ctx, *lease, 50); err != nil {
			t.Fatalf("advance planning round %d: %v", planned, err)
		}
	}
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the TRC-20 sweep: %v", err)
	}
	if got := f.scalar(t, `SELECT count(*) FROM evm_sweep_erc20_plan_legs WHERE blockchain_id = ?`,
		f.blockchainID); got != 1 {
		t.Fatalf("the plan has %d legs, want the token transfer alone", got)
	}
}

func (f *tronTRC20SweepFixture) sun(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	return decimal.RequireFromString(f.text(t, query, args...)).Shift(6).IntPart()
}

// fee_limit caps only energy and Tron burns the bandwidth beside it: a leg signed at its whole ceiling could be
// charged above its hold, and settlement then refused it on every pass.
func TestATronTokenLegSignsTheEnergyShareOfItsHold(t *testing.T) {
	f := newTronTRC20SweepFixture(t)
	f.reserveTokenLegAlone(t)
	ceiling := f.sun(t, `SELECT (maximum_fee_atomic / 1000000)::text FROM evm_sweep_erc20_plan_legs
		WHERE blockchain_id = ?`, f.blockchainID)
	hold := f.sun(t, `SELECT amount::text FROM evm_sweep_fee_reservations
		WHERE blockchain_id = ? AND status = 'active'`, f.blockchainID)
	if ceiling != feeLimitTestCeilingSun || hold != ceiling {
		t.Fatalf("leg ceiling %d and hold %d, want both %d: the energy padded for the dynamic factor",
			ceiling, hold, feeLimitTestCeilingSun)
	}

	tokenHash := f.broadcastNext(t, "token_transfer")
	var wire []byte
	if err := f.db.Raw(`SELECT signed_transaction_bytes FROM evm_sweep_signed_transaction_intents
		WHERE blockchain_id = ? AND tx_hash = ?`, f.blockchainID, tokenHash).Row().Scan(&wire); err != nil {
		t.Fatalf("read the signed token leg: %v", err)
	}
	var signed core_tronpb.Transaction
	if err := proto.Unmarshal(wire, &signed); err != nil || signed.RawData == nil {
		t.Fatalf("decode the signed token leg: %v", err)
	}
	if want := hold - 400*1000; signed.RawData.FeeLimit != want {
		t.Fatalf("signed fee_limit %d, want the hold %d less its 400-byte bandwidth: %d",
			signed.RawData.FeeLimit, hold, want)
	}

	// The most the chain can take: energy up to the fee limit, and the signed bytes' bandwidth with none free.
	charged := signed.RawData.FeeLimit + int64(len(wire)+64)*1000
	f.advanceHead(t)
	f.confirm(t, tokenHash, f.deposit.Address(), f.depositRowID, charged)
	if result := f.settle(t); !result.Settled || !result.ItemSettled || result.Failed {
		t.Fatalf("a token leg charged %d sun under its %d sun hold settled as %+v", charged, hold, result)
	}
	if got := f.text(t, `SELECT status || '/' || (SELECT count(*) FROM evm_sweep_transaction_links
		WHERE blockchain_id = ?) FROM evm_sweep_fee_reservations WHERE blockchain_id = ?`,
		f.blockchainID, f.blockchainID); got != "consumed/1" {
		t.Fatalf("hold/links = %s, want consumed/1", got)
	}
}

// A vote that raised the energy price since planning would run the leg out of energy at its old ceiling, burning the
// whole fee limit: the leg signs nothing and its plan ends, so the next session plans it at today's price.
func TestATronTokenLegPricedPastItsCeilingAtSigningIsPlannedAgain(t *testing.T) {
	f := newTronTRC20SweepFixture(t)
	f.reserveTokenLegAlone(t)
	f.node.prices.EnergyPerUnit = 421

	if err := f.worker.ProcessNext(context.Background()); !errors.Is(err, ErrStalePlanEvidence) {
		t.Fatalf("the token leg at a price above its plan's = %v, want its plan's evidence stale", err)
	}
	if got := f.scalar(t, `SELECT count(*) FROM evm_sweep_signed_transaction_intents WHERE blockchain_id = ?`,
		f.blockchainID); got != 0 || f.broadcaster.calls != 0 {
		t.Fatalf("%d legs signed and %d sent at a price above the plan's, want none", got, f.broadcaster.calls)
	}
	if got := f.text(t, `SELECT item.status || '/' || COALESCE(item.skip_reason_code, '-') || '/' || hold.status
		FROM evm_sweep_items AS item JOIN evm_sweep_fee_reservations AS hold ON hold.evm_sweep_item_id = item.id
		WHERE item.blockchain_id = ? AND item.chain_asset_id = ?`, f.blockchainID, f.tokenAsset); got !=
		"skipped/plan_expired_unsigned/released" {
		t.Fatalf("item/hold = %s, want the plan ended unsigned for the next session", got)
	}
}

// Behind its top-up the plan cannot end, so a price past the token leg's ceiling leaves it unsigned and open until the
// price is back within it.
func TestATronTokenLegBehindItsTopUpWaitsOutAPriceRise(t *testing.T) {
	f := newTronTRC20SweepFixture(t)
	f.reserve(t)
	gasHash := f.broadcastNext(t, "gas_top_up")
	f.topUpLands(t, gasHash)
	f.settle(t)
	ctx := context.Background()
	if _, _, err := f.store.ObserveTronTRC20Balances(ctx, f.itemID(t), f.worker.observation); err != nil {
		t.Fatalf("observe after the top-up: %v", err)
	}
	lease, err := f.executions.ClaimPreparation(ctx, tronSweepFixtureOwner, 2*time.Minute, []uuid.UUID{f.blockchainID})
	if err != nil || lease == nil || lease.Kind != "token_transfer" {
		t.Fatalf("claim the token leg: lease=%+v err=%v", lease, err)
	}
	planned := f.node.prices
	f.node.prices.EnergyPerUnit++
	if _, err := f.executions.PrepareTronSignedAttempt(ctx, *lease, f.worker.planning); !errors.Is(err,
		ErrExecutionConflict) || errors.Is(err, ErrStalePlanEvidence) {
		t.Fatalf("the token leg behind its top-up at a higher price = %v, want it to wait", err)
	}
	if got := f.scalar(t, `SELECT count(*) FROM evm_sweep_signed_transaction_intents
		WHERE evm_sweep_leg_execution_id = ?`, lease.ExecutionID); got != 0 {
		t.Fatal("the token leg was signed at a price past its ceiling")
	}
	f.node.prices = planned
	if prepared, err := f.executions.PrepareTronSignedAttempt(ctx, *lease, f.worker.planning); err != nil ||
		prepared == nil {
		t.Fatalf("back at its planned price the token leg = %v, %v, want it signed", prepared, err)
	}
}

// One maintenance period may raise a busy contract's energy by the chain's increase factor; the ceiling rounds up.
func TestATokenCeilingPadsItsEnergyForTheDynamicEnergyFactor(t *testing.T) {
	prices := TronFeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 420, EnergyIncreaseFactor: 2_000}
	// 13,046 at 20% is 2,609.2 energy: 2,610 is padded.
	token, err := tronMaximumFeeSun(TronTRC20TransferRequirement(13_046), prices)
	if want := int64(400*1000 + (13_046+2_610)*420); err != nil || token != want {
		t.Fatalf("token ceiling = %d, %v, want %d", token, err, want)
	}
	native, err := tronMaximumFeeSun(TronNativeTransferRequirement(), prices)
	if err != nil || native != tronNativeTransferBytes*1000 {
		t.Fatalf("native ceiling = %d, %v, want its bandwidth alone: a TRX transfer burns no energy", native, err)
	}
	prices.EnergyIncreaseFactor = 0
	if token, err := tronMaximumFeeSun(TronTRC20TransferRequirement(13_046), prices); err != nil ||
		token != 400*1000+13_046*420 {
		t.Fatalf("token ceiling without a dynamic energy model = %d, %v, want the estimate unpadded", token, err)
	}
	prices.EnergyIncreaseFactor = -1
	if _, err := tronMaximumFeeSun(TronTRC20TransferRequirement(13_046), prices); err == nil ||
		!strings.Contains(err.Error(), "dynamic energy increase factor cannot be negative") {
		t.Fatalf("a negative increase factor gave %v, want the refusal", err)
	}
}

// The energy share is the ceiling less the bandwidth at today's price; none left, or no price, signs nothing.
func TestATokenLegWhoseCeilingCannotCoverItsBandwidthIsNotSigned(t *testing.T) {
	reference := tronoutbound.ReferenceBlock{Number: 1, ID: make([]byte, 32)}
	now := time.Now().UTC()
	for _, test := range []struct {
		name      string
		ceiling   string
		bandwidth int64
	}{
		{"a ceiling that is only its bandwidth", "400000", 1000},
		{"no bandwidth price", "15000000", 0},
	} {
		authority, resolved := trc20SigningFixture(t, models.EVMSweepERC20PlanLegKindTokenTransfer)
		authority.Evidence.erc20Leg.MaximumFeeAtomic = exactFromString(t, test.ceiling)
		_, err := tronSweepRequest(authority, resolved, reference, test.bandwidth, now)
		if !errors.Is(err, ErrExecutionConflict) ||
			!strings.Contains(err.Error(), "the TRC-20 leg's fee ceiling leaves no energy beside its bandwidth") {
			t.Fatalf("%s: err = %v, want the no-energy refusal", test.name, err)
		}
	}
	authority, resolved := trc20SigningFixture(t, models.EVMSweepERC20PlanLegKindTokenTransfer)
	authority.Evidence.erc20Leg.MaximumFeeAtomic = exactFromString(t, "400001")
	request, err := tronSweepRequest(authority, resolved, reference, 1000, now)
	if err != nil || request.FeeLimitSun != 1 {
		t.Fatalf("a ceiling one sun above its bandwidth signed fee limit %d, %v, want 1", request.FeeLimitSun, err)
	}
}

// Like java-tron's getchainparameters: every key the node knows, in no promised order.
type chainParametersNode struct {
	api_tronpb.UnimplementedWalletServer
	parameters map[string]int64
}

func (n *chainParametersNode) GetChainParameters(
	context.Context, *api_tronpb.EmptyMessage,
) (*core_tronpb.ChainParameters, error) {
	var out core_tronpb.ChainParameters
	for key, value := range n.parameters {
		out.ChainParameter = append(out.ChainParameter, &core_tronpb.ChainParameters_ChainParameter{Key: key, Value: value})
	}
	return &out, nil
}

func TestTronFeePricesCarryTheDynamicEnergyIncreaseFactor(t *testing.T) {
	node := &chainParametersNode{parameters: map[string]int64{
		"getTransactionFee": 1000, "getEnergyFee": 210, "getCreateNewAccountFeeInSystemContract": 1_000_000,
		"getDynamicEnergyIncreaseFactor": 2_000, "getDynamicEnergyMaxFactor": 34_000, "getAllowDynamicEnergy": 1,
	}}
	sweepNode := serveTronNode(t, node)
	prices, err := sweepNode.FeePricesAtHead(context.Background())
	if want := (TronFeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 210, AccountCreationSun: 1_000_000,
		EnergyIncreaseFactor: 2_000, EnergyMaxFactor: 34_000}); err != nil || prices != want {
		t.Fatalf("prices = %+v, %v, want %+v", prices, err, want)
	}
	node.parameters["getDynamicEnergyMaxFactor"] = -1
	if _, err := sweepNode.FeePricesAtHead(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "Tron dynamic energy max factor is negative: -1") {
		t.Fatalf("a negative max factor gave %v, want the refusal", err)
	}
	node.parameters["getDynamicEnergyIncreaseFactor"] = -1
	if _, err := sweepNode.FeePricesAtHead(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "Tron dynamic energy increase factor is negative: -1") {
		t.Fatalf("a negative increase factor gave %v, want the refusal", err)
	}
}

// Under dynamic energy a factor the node leaves out would read zero and price no rise: that is no answer, not a price.
func TestTronFeePricesUnderDynamicEnergyRefuseAFactorLeftOut(t *testing.T) {
	answer := func(allowed int64, leftOut string) map[string]int64 {
		parameters := map[string]int64{"getTransactionFee": 1000, "getEnergyFee": 210,
			"getDynamicEnergyIncreaseFactor": 2_000, "getDynamicEnergyMaxFactor": 34_000, "getAllowDynamicEnergy": allowed}
		delete(parameters, leftOut)
		return parameters
	}
	for _, leftOut := range []string{"getDynamicEnergyIncreaseFactor", "getDynamicEnergyMaxFactor"} {
		_, err := serveTronNode(t, &chainParametersNode{parameters: answer(1, leftOut)}).
			FeePricesAtHead(context.Background())
		var unanswered *TronSweepRPCError
		if !errors.As(err, &unanswered) || !strings.Contains(errors.Unwrap(err).Error(), "factors are not usable") {
			t.Fatalf("dynamic energy without %s gave %v, want an unanswered read", leftOut, err)
		}
	}
	prices, err := serveTronNode(t, &chainParametersNode{parameters: answer(0, "getDynamicEnergyMaxFactor")}).
		FeePricesAtHead(context.Background())
	if err != nil || prices.EnergyMaxFactor != 0 || prices.EnergyIncreaseFactor != 2_000 {
		t.Fatalf("without dynamic energy the prices are %+v, %v, want the chain's own zero", prices, err)
	}
}
