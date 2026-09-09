package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

var (
	// ErrTronPlanningNode reports the node is not the network this deployment
	// expects, or answered something a fee ceiling cannot be built from.
	ErrTronPlanningNode = errors.New("Tron sweep planning node identity is invalid")
	// ErrNoTronPlanItem reports there is no eligible Tron item to plan.
	ErrNoTronPlanItem = errors.New("no eligible Tron native sweep item")
)

// TronPlanningNetwork binds one admitted network to the node and deployment
// policy a Tron plan is quoted against.
type TronPlanningNetwork struct {
	blockchainID uuid.UUID
	reference    string
	provider     string
	node         TronSweepRPC
	policyDigest string
}

func NewTronPlanningNetwork(
	blockchainID uuid.UUID,
	reference string,
	provider string,
	node TronSweepRPC,
	policyDigest string,
) (TronPlanningNetwork, error) {
	provider = strings.TrimSpace(provider)
	if blockchainID == uuid.Nil || nilInterface(node) ||
		!validObservationProvider(provider) {
		return TronPlanningNetwork{}, errors.New("invalid Tron sweep planning network")
	}
	if !matchesPOSIX(TronProfile.ReferencePattern, reference) {
		return TronPlanningNetwork{}, fmt.Errorf(
			"%q is not a Tron runtime reference", reference,
		)
	}
	// The schema requires the sha256 form; an unset digest fails the fee-shape
	// CHECK after a node round trip.
	if !matchesPOSIX(`^sha256:[0-9a-f]{64}$`, policyDigest) {
		return TronPlanningNetwork{}, fmt.Errorf(
			"Tron sweep planning requires a sha256 fee policy digest, got %q", policyDigest,
		)
	}
	return TronPlanningNetwork{
		blockchainID: blockchainID, reference: reference, provider: provider,
		node: node, policyDigest: policyDigest,
	}, nil
}

// PlanTronNativeLeg fixes an immutable TRX sweep plan for one observed item.
// The durable body is planReferenceNativeLeg, shared with Solana and XRPL; the
// conservation arithmetic (ceiling = retain + maximum_fee + amount, which the
// schema CHECKs) is calculateTronNativePlan, and only the fee quote differs.
func (s *Store) PlanTronNativeLeg(
	ctx context.Context,
	itemID uuid.UUID,
	observationID uuid.UUID,
	network TronPlanningNetwork,
) (models.EVMSweepNativePlan, bool, error) {
	return planReferenceNativeLeg(s, ctx, itemID, observationID,
		referenceNativeLegPlanner[nativePlanClaim]{
			blockchainID: network.blockchainID,
			profile:      TronProfile,
			nodeErr:      ErrTronPlanningNode,
			badRequest:   "invalid Tron native sweep planning request",
			validNetwork: func() bool {
				return network.blockchainID != uuid.Nil && !nilInterface(network.node)
			},
			prepare: s.prepareNativePlan,
			validate: func(plan models.EVMSweepNativePlan, claim nativePlanClaim) bool {
				return validTronNativePlan(plan, claim, network)
			},
			sameClaim: sameNativePlanClaim,
			needsFee:  nativePlanNeedsFee,
			quote: func(
				ctx context.Context, claim nativePlanClaim, quoteStartedAt time.Time,
			) (*referenceNativeFeeEvidence, error) {
				return quoteTronNativeFee(ctx, claim, network, quoteStartedAt)
			},
			build: func(
				claim nativePlanClaim, fee *referenceNativeFeeEvidence,
			) (models.EVMSweepNativePlan, error) {
				return buildTronNativePlan(claim, network, fee)
			},
		})
}

// quoteTronNativeFee prices one TRX transfer at the node's current prices.
func quoteTronNativeFee(
	ctx context.Context,
	claim nativePlanClaim,
	network TronPlanningNetwork,
	quoteStartedAt time.Time,
) (*referenceNativeFeeEvidence, error) {
	// Identity first: a node on the wrong network returns well-formed prices for
	// a chain this plan never reaches.
	observedReference, err := network.node.NetworkReference(ctx)
	if err != nil {
		return nil, err
	}
	if observedReference != network.reference {
		return nil, ErrTronPlanningNode
	}

	// Stamped before the round trip, so its duration counts against the window.
	if quoteStartedAt.IsZero() {
		return nil, errors.New("Tron fee quote requires a database timestamp")
	}
	prices, err := network.node.FeePricesAtHead(ctx)
	if err != nil {
		return nil, err
	}
	maximumFeeSun, err := tronMaximumFeeSun(TronNativeTransferRequirement(), prices)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTronPlanningNode, err)
	}
	// Anchored to the observation's canonical block, where the confirmed balance
	// was projected, not to the node's head.
	if claim.Observation.BlockHash == "" {
		return nil, fmt.Errorf("%w: observation carries no canonical block hash", ErrTronPlanningNode)
	}
	return &referenceNativeFeeEvidence{
		maximumFeeAtomic: maximumFeeSun,
		quoteStartedAt:   quoteStartedAt,
		blockHash:        claim.Observation.BlockHash,
		blockPosition:    claim.Observation.BlockPosition,
	}, nil
}

// buildTronNativePlan renders the plan row in the shape the tron_resource CHECK
// arm accepts; every EVM fee field is explicitly zero.
func buildTronNativePlan(
	claim nativePlanClaim,
	network TronPlanningNetwork,
	fee *referenceNativeFeeEvidence,
) (models.EVMSweepNativePlan, error) {
	var maximumFee *big.Int
	if fee != nil {
		maximumFee = big.NewInt(fee.maximumFeeAtomic)
	}
	outcome, amount := calculateTronNativePlan(
		claim.CeilingAtomic, claim.MinimumAtomic, claim.RetainAtomic, maximumFee,
	)
	plan := models.EVMSweepNativePlan{
		ID:             nativePlanID(claim.Item.ItemID, claim.Observation.ID),
		EVMSweepItemID: claim.Item.ItemID, BalanceObservationID: claim.Observation.ID,
		BlockchainID: claim.Session.BlockchainID, ChainAssetID: claim.Session.ChainAssetID,
		Outcome:       outcome,
		SourceAddress: claim.Item.SourceAddress,
		// Canonical since the session was opened.
		DestinationAddress: claim.Session.TreasuryAddress,
		// Zero off EIP-155; storedReplayFence renders it NULL.
		EIP155ChainID:            storedReplayFence(claim.Item.ChainID),
		SweepPolicyDigest:        claim.Session.SweepPolicyDigest,
		BalanceCeilingAtomic:     exactAtomic(claim.CeilingAtomic),
		MinimumSweepAmountAtomic: exactAtomic(claim.MinimumAtomic),
		RetainAmountAtomic:       exactAtomic(claim.RetainAtomic),
		FeePolicy:                "none",
		FeeMode:                  models.EVMSweepFeeModeNone,
		FeeObservedBaseFeeAtomic: exactAtomic(big.NewInt(0)),
		LegacyGasPriceAtomic:     exactAtomic(big.NewInt(0)),
		MaxPriorityFeeAtomic:     exactAtomic(big.NewInt(0)),
		MaxFeePerGasAtomic:       exactAtomic(big.NewInt(0)),
		MaximumFeeAtomic:         exactAtomic(big.NewInt(0)),
		AmountAtomic:             exactAtomic(amount),
	}
	if fee == nil {
		return plan, nil
	}
	plan.FeeMode = models.EVMSweepFeeModeTronResource
	// 'normal' because the CHECK requires one of three speeds and governance
	// pricing offers no choice; if Tron gains one, this field has to grow.
	plan.FeePolicy = tronSweepFeePolicy
	plan.FeeProvider = network.provider
	plan.FeePolicyDigest = network.policyDigest
	quoteStartedAt := fee.quoteStartedAt
	plan.FeeQuoteStartedAt = &quoteStartedAt
	plan.FeeObservedBlockHash = fee.blockHash
	plan.FeeObservedBlockPosition = fee.blockPosition
	plan.MaximumFeeAtomic = exactAtomic(big.NewInt(fee.maximumFeeAtomic))
	// gas_limit stays 0: the tron_resource fee-shape arm refuses anything else.
	plan.GasLimit = 0
	return plan, nil
}

// calculateTronNativePlan is calculateNativePlan with a plain fee amount: the
// EVM version takes an *evmoutbound.TransferFeeEstimate a Tron plan cannot
// construct. The conservation identity is the one the schema enforces.
func calculateTronNativePlan(
	ceiling *big.Int,
	minimum *big.Int,
	retain *big.Int,
	maximumFee *big.Int,
) (models.EVMSweepNativePlanOutcome, *big.Int) {
	if ceiling.Sign() == 0 {
		return models.EVMSweepNativePlanOutcomeZeroBalance, new(big.Int)
	}
	available := new(big.Int).Sub(new(big.Int).Set(ceiling), retain)
	if maximumFee != nil {
		available.Sub(available, maximumFee)
	}
	if available.Sign() <= 0 || available.Cmp(minimum) <= 0 {
		return models.EVMSweepNativePlanOutcomeBelowThreshold, new(big.Int)
	}
	return models.EVMSweepNativePlanOutcomeTransfer, available
}

// validTronNativePlan cross-checks a persisted plan against the claim it was
// built from, so a replay cannot accept a plan built for different evidence.
func validTronNativePlan(
	plan models.EVMSweepNativePlan,
	claim nativePlanClaim,
	network TronPlanningNetwork,
) bool {
	if !sameNativePlanIdentity(plan, claim, claim.RetainAtomic) {
		return false
	}
	if plan.Outcome != models.EVMSweepNativePlanOutcomeTransfer {
		// A non-transfer plan quoted no fee, so every fee field must be inert.
		return plan.FeeMode == models.EVMSweepFeeModeNone &&
			plan.MaximumFeeAtomic.Cmp(exactAtomic(big.NewInt(0))) == 0 &&
			plan.AmountAtomic.Cmp(exactAtomic(big.NewInt(0))) == 0
	}
	// Recomputed rather than trusted, so a wrong amount is refused on replay.
	if plan.FeeMode != models.EVMSweepFeeModeTronResource ||
		plan.FeeProvider != network.provider ||
		// The schema admits all three speeds; only 'normal' is this chain's.
		plan.FeePolicy != tronSweepFeePolicy ||
		plan.FeePolicyDigest != network.policyDigest ||
		plan.FeeQuoteStartedAt == nil ||
		plan.FeeObservedBlockHash != claim.Observation.BlockHash ||
		plan.GasLimit != 0 {
		return false
	}
	spent := new(big.Int).Add(
		plan.RetainAmountAtomic.Coefficient(), plan.MaximumFeeAtomic.Coefficient(),
	)
	spent.Add(spent, plan.AmountAtomic.Coefficient())
	return spent.Cmp(plan.BalanceCeilingAtomic.Coefficient()) == 0
}
