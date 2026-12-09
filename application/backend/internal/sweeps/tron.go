package sweeps

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/tronoutbound"

	"github.com/google/uuid"
)

var (
	ErrTronPlanningNode          = errors.New("Tron sweep planning node identity is invalid")
	ErrTronTRC20PlanNode         = errors.New("Tron TRC-20 sweep planning node identity is invalid")
	ErrTronTRC20PlanUnaffordable = errors.New("Tron TRC-20 sweep plan cannot fund its own fees")
	// Back-pressure: the token's sweeps wait unplanned, uncharged, until the price falls or the limit rises.
	ErrTronTokenLegOverTheFeeLimit = errors.New("a Tron token sweep needs a fee limit above " +
		"TRON_OUTBOUND_FEE_LIMIT_SUN at today's energy price")
)

// Over-estimates, as the size is known only after signing; tronoutbound proves them against its builder.
const (
	TronNativeTransferBytes = int64(tronoutbound.NativeTransferBandwidthBytes)
	TronTRC20TransferBytes  = int64(tronoutbound.TRC20TransferBandwidthBytes)
)

// Bump only for a plan that must never be signed: a bump makes every unsigned plan a conflict at deploy, while signing
// re-quotes the token leg anyway (stillPriced). The byte constants are already in the digest.
const tronFeePolicyVersion = "tron-sweep-fee-v3"

func TronFeePolicyDigest() string {
	sum := sha256.Sum256([]byte(tronFeePolicyDigestInput(
		TronNativeTransferBytes, TronTRC20TransferBytes,
	)))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func tronFeePolicyDigestInput(nativeBytes, trc20Bytes int64) string {
	return fmt.Sprintf(
		"%s:native_bytes=%d:trc20_bytes=%d:free_resources_ignored=true"+
			":top_up_assumes_account_activation=true",
		tronFeePolicyVersion, nativeBytes, trc20Bytes,
	)
}

type TronFeeRequirement struct {
	Bandwidth int64
	Energy    int64
	// Tron charges the sender an activation fee when the destination account does not exist yet.
	RequiresAccountCreation bool
}

func TronNativeTransferRequirement() TronFeeRequirement {
	return TronFeeRequirement{Bandwidth: TronNativeTransferBytes}
}

// Always assumes activation: under-reserving would burn treasury TRX outside the hold.
func TronAccountActivatingTransferRequirement() TronFeeRequirement {
	return TronFeeRequirement{
		Bandwidth: TronNativeTransferBytes, RequiresAccountCreation: true,
	}
}

// energy is the ceiling the token can reach (tronoutbound.TRC20FeeLimitEnergy).
func TronTRC20TransferRequirement(energy int64) TronFeeRequirement {
	return TronFeeRequirement{Bandwidth: TronTRC20TransferBytes, Energy: energy}
}

// Ignores free and staked resources: they may be spent by the time the pinned plan is sent.
func TronMaximumFeeSun(
	requirement TronFeeRequirement,
	prices tronoutbound.FeePrices,
) (int64, error) {
	if requirement.Bandwidth <= 0 {
		return 0, fmt.Errorf(
			"Tron fee requirement needs a positive transaction size, got %d",
			requirement.Bandwidth,
		)
	}
	if requirement.Energy < 0 {
		return 0, fmt.Errorf(
			"Tron fee requirement energy cannot be negative, got %d", requirement.Energy,
		)
	}
	if prices.BandwidthPerByte <= 0 || prices.EnergyPerUnit <= 0 {
		return 0, errors.New("Tron fee prices must both be positive to quote a ceiling")
	}

	bandwidthFee, err := TronMultiply(requirement.Bandwidth, prices.BandwidthPerByte)
	if err != nil {
		return 0, fmt.Errorf("bandwidth fee: %w", err)
	}
	energyFee, err := TronMultiply(requirement.Energy, prices.EnergyPerUnit)
	if err != nil {
		return 0, fmt.Errorf("energy fee: %w", err)
	}
	activationFee := int64(0)
	if requirement.RequiresAccountCreation {
		if prices.AccountCreationSun < 0 {
			return 0, errors.New("Tron account creation fee is negative")
		}
		activationFee = prices.AccountCreationSun
	}
	if bandwidthFee > math.MaxInt64-energyFee {
		return 0, errors.New("Tron fee ceiling overflows int64")
	}
	total := bandwidthFee + energyFee
	if total > math.MaxInt64-activationFee {
		return 0, errors.New("Tron fee ceiling overflows int64")
	}
	total += activationFee
	if total <= 0 {
		return 0, errors.New("Tron fee ceiling computed as zero")
	}
	return total, nil
}

func TronMultiply(left, right int64) (int64, error) {
	if left == 0 || right == 0 {
		return 0, nil
	}
	product := left * right
	if product/right != left {
		return 0, fmt.Errorf("%d * %d overflows int64", left, right)
	}
	return product, nil
}

// Every Tron price a sweep reads is the head's: Tron serves no historical state.
type TronPricingRPC interface {
	ReferenceNode
	FeePricesAtHead(context.Context) (tronoutbound.FeePrices, error)
	// Spendable sun; a missing account is zero.
	AccountBalanceAtHead(context.Context, string) (*big.Int, error)
	EstimateEnergyAtHead(ctx context.Context, owner, contract string, data []byte) (tronoutbound.Energy, error)
	// The token's dynamic energy factor this maintenance period, in 1/10000.
	EnergyFactorAtHead(ctx context.Context, contract string) (int64, error)
}

// What a Tron, Solana or XRPL plan binds: the network its node must answer as.
type ReferenceNetwork struct {
	BlockchainID uuid.UUID
	Reference    string
}

// A native sweep: the source burns its own bandwidth, so amount = ceiling - retain - the bandwidth fee, and the 1 TRX
// that opens a treasury which holds none: java-tron refuses a transfer that leaves its sender short of either.
func PriceTronNative(
	ctx context.Context, node TronPricingRPC, network ReferenceNetwork, holding Holding, now Clock,
) (Plan, error) {
	return priceReferenceNative(holding, now, true, func(startedAt time.Time) (int64, error) {
		// Identity first: a node on the wrong network returns well-formed prices for another chain.
		if err := identifyReference(ctx, network.BlockchainID, network.Reference, node, ErrTronPlanningNode); err != nil {
			return 0, err
		}
		// Stamped before the round trip, so its duration counts against the freshness window.
		if startedAt.IsZero() {
			return 0, errors.New("Tron fee quote requires a database timestamp")
		}
		prices, err := node.FeePricesAtHead(ctx)
		if err != nil {
			return 0, err
		}
		treasury, err := node.AccountBalanceAtHead(ctx, holding.Treasury)
		if err != nil {
			return 0, err
		}
		requirement := TronNativeTransferRequirement()
		if treasury.Sign() == 0 {
			requirement = TronAccountActivatingTransferRequirement()
		}
		maximumFeeSun, err := TronMaximumFeeSun(requirement, prices)
		if err != nil {
			return 0, fmt.Errorf("%w: %v", ErrTronPlanningNode, err)
		}
		// Anchored to the observation's canonical block, where the balance was projected, not the head.
		if holding.BlockHash == "" {
			return 0, fmt.Errorf("%w: observation carries no canonical block hash", ErrTronPlanningNode)
		}
		return maximumFeeSun, nil
	})
}

// A token sweep: the source's TRX pays the token leg, and a treasury top-up priced for activation covers what it lacks.
// One price reading for both legs: two readings could yield an aggregate that funds neither. feeLimitSun is the most a
// token leg may sign as its fee limit (TRON_OUTBOUND_FEE_LIMIT_SUN); zero leaves it uncapped.
func PriceTronTRC20(
	ctx context.Context, node TronPricingRPC, network ReferenceNetwork, feeLimitSun int64, holding Holding, now Clock,
) (Plan, error) {
	verdict, amount := Amount(holding.Ceiling, holding.Minimum, holding.Retain, nil)
	if verdict != VerdictTransfer {
		return Plan{Verdict: verdict, Amount: amount, MaxFee: new(big.Int)}, nil
	}
	if err := identifyReference(ctx, network.BlockchainID, network.Reference, node, ErrTronTRC20PlanNode); err != nil {
		return Plan{}, err
	}
	// Encoded by the signing package, so the bytes priced are the bytes later signed.
	transferData, err := tronoutbound.TRC20TransferData(holding.Treasury, amount)
	if err != nil {
		return Plan{}, err
	}
	startedAt, err := now()
	if err != nil {
		return Plan{}, err
	}
	prices, err := node.FeePricesAtHead(ctx)
	if err != nil {
		return Plan{}, err
	}
	tokenFeeSun, err := QuoteTronTRC20Transfer(ctx, node, prices, holding.Source, holding.Token, transferData)
	if err != nil {
		return Plan{}, err
	}
	// The fee limit the leg would sign (its ceiling less its bandwidth): a node's quote alone sets the treasury's
	// top-up, so the payouts' limit caps it.
	bandwidthSun, err := TronMultiply(TronTRC20TransferBytes, prices.BandwidthPerByte)
	if err != nil {
		return Plan{}, err
	}
	if feeLimitSun > 0 && tokenFeeSun-bandwidthSun > feeLimitSun {
		return Plan{}, ErrTronTokenLegOverTheFeeLimit
	}
	// Against the observed native ceiling (what conservation checks), not a fresh head read.
	tokenMaximum := big.NewInt(tokenFeeSun)
	shortfall := TopUpShortfall(tokenMaximum, holding.NativeCeiling)
	plan := Plan{
		Verdict: verdict, Amount: amount, MaxFee: new(big.Int).Set(tokenMaximum),
		Quote: &Quote{StartedAt: startedAt, BlockHash: holding.BlockHash, BlockPosition: holding.BlockPosition},
	}
	if shortfall.Sign() > 0 {
		topUpFeeSun, err := TronMaximumFeeSun(TronAccountActivatingTransferRequirement(), prices)
		if err != nil {
			return Plan{}, err
		}
		plan.Legs = append(plan.Legs, Leg{
			Kind: LegGasTopUp, From: holding.Treasury, To: holding.Source, Value: shortfall,
			MaxFee: big.NewInt(topUpFeeSun),
		})
		plan.MaxFee.Add(plan.MaxFee, big.NewInt(topUpFeeSun))
	}
	if plan.MaxFee.Sign() <= 0 || plan.MaxFee.BitLen() > 256 {
		return Plan{}, ErrTronTRC20PlanUnaffordable
	}
	plan.Legs = append(plan.Legs, Leg{
		Kind: LegTransfer, From: holding.Source, To: holding.Token, Value: new(big.Int), Data: transferData,
		MaxFee: tokenMaximum,
	})
	return plan, nil
}

// A token leg's ceiling in sun at prices, as planning holds it and signing checks it again: the energy a payout of the
// token signs for (tronoutbound.TRC20FeeLimitEnergy), and the bandwidth beside it.
func QuoteTronTRC20Transfer(
	ctx context.Context, node TronPricingRPC, prices tronoutbound.FeePrices, source, contract string, transferData []byte,
) (int64, error) {
	// Also proves the transfer moves: a revert errors, and so does a return but true with no Transfer logged.
	own, err := node.EstimateEnergyAtHead(ctx, source, contract, transferData)
	if err != nil {
		return 0, err
	}
	// A treasury a payout empties first is written as a new holder, at about twice a holder's energy on USDT.
	newHolder, err := node.EstimateEnergyAtHead(ctx, source, contract, evmoutbound.NewHolderTransferData(transferData))
	held := &newHolder
	// A token that refuses a new holder is priced one more write from zero.
	if errors.Is(err, tronoutbound.ErrTransferRefused) {
		held, err = nil, nil
	}
	if err != nil {
		return 0, err
	}
	factor, err := node.EnergyFactorAtHead(ctx, contract)
	if err != nil {
		return 0, err
	}
	energy, err := tronoutbound.TRC20FeeLimitEnergy(prices, factor, own, held)
	if err != nil {
		return 0, err
	}
	if !energy.IsInt64() {
		return 0, errors.New("Tron token energy ceiling overflows int64")
	}
	return TronMaximumFeeSun(TronTRC20TransferRequirement(energy.Int64()), prices)
}

// A reference family's native sweep at one flat fee ceiling (sun, lamports or drops); sourcePays puts the fee in the
// amount's sum, as Tron and XRPL burn it from the source and Solana's treasury pays it.
func priceReferenceNative(
	holding Holding, now Clock, sourcePays bool, quote func(startedAt time.Time) (int64, error),
) (Plan, error) {
	if !NeedsFee(holding.Ceiling, holding.Minimum, holding.Retain) {
		verdict, amount := Amount(holding.Ceiling, holding.Minimum, holding.Retain, nil)
		return Plan{Verdict: verdict, Amount: amount, MaxFee: new(big.Int)}, nil
	}
	// Database clock: the CHECK requires fee_quote_started_at <= planned_at, stamped by clock_timestamp().
	startedAt, err := now()
	if err != nil {
		return Plan{}, err
	}
	fee, err := quote(startedAt)
	if err != nil {
		return Plan{}, err
	}
	maxFee := big.NewInt(fee)
	var inAmount *big.Int
	if sourcePays {
		inAmount = maxFee
	}
	verdict, amount := Amount(holding.Ceiling, holding.Minimum, holding.Retain, inAmount)
	return Plan{
		Verdict: verdict, Amount: amount, MaxFee: maxFee,
		Legs:  []Leg{{Kind: LegTransfer, From: holding.Source, To: holding.Treasury, Value: amount, MaxFee: maxFee}},
		Quote: &Quote{StartedAt: startedAt, BlockHash: holding.BlockHash, BlockPosition: holding.BlockPosition},
	}, nil
}
