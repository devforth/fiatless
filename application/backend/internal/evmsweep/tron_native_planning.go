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
	ErrTronPlanningNode = errors.New("Tron sweep planning node identity is invalid")
	ErrNoTronPlanItem   = errors.New("no eligible Tron native sweep item")
)

type TronPlanningNetwork struct {
	blockchainID uuid.UUID
	reference    string
	provider     string
	node         TronSweepRPC
	policyDigest string
	// The most a token leg may sign as its fee limit (TRON_OUTBOUND_FEE_LIMIT_SUN); zero leaves it uncapped.
	feeLimitSun int64
}

// A payout of the token waits past this limit, and so does its sweep (WithFeeLimit's caller is the composition root).
func (network TronPlanningNetwork) WithFeeLimit(sun int64) TronPlanningNetwork {
	network.feeLimitSun = sun
	return network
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

func quoteTronNativeFee(
	ctx context.Context,
	claim nativePlanClaim,
	network TronPlanningNetwork,
	quoteStartedAt time.Time,
) (*referenceNativeFeeEvidence, error) {
	// Identity first: a node on the wrong network returns well-formed prices for another chain.
	if err := onceABurst(ctx, network.blockchainID, func() error {
		observedReference, err := network.node.NetworkReference(ctx)
		if err != nil {
			return err
		}
		if observedReference != network.reference {
			return ErrTronPlanningNode
		}
		return nil
	}); err != nil {
		return nil, err
	}

	// Stamped before the round trip, so its duration counts against the freshness window.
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
	// Anchored to the observation's canonical block, where the balance was projected, not the head.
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

func buildTronNativePlan(
	claim nativePlanClaim,
	network TronPlanningNetwork,
	fee *referenceNativeFeeEvidence,
) (models.EVMSweepNativePlan, error) {
	var maximumFee *big.Int
	if fee != nil {
		maximumFee = big.NewInt(fee.maximumFeeAtomic)
	}
	outcome, amount := calculateNativePlan(
		claim.CeilingAtomic, claim.MinimumAtomic, claim.RetainAtomic, maximumFee,
	)
	plan := newNativePlanShell(claim, outcome, amount, claim.RetainAtomic)
	if fee == nil {
		return plan, nil
	}
	plan.FeeMode = models.EVMSweepFeeModeTronResource
	plan.FeePolicy = tronSweepFeePolicy
	plan.FeeProvider = network.provider
	plan.FeePolicyDigest = network.policyDigest
	quoteStartedAt := fee.quoteStartedAt
	plan.FeeQuoteStartedAt = &quoteStartedAt
	plan.FeeObservedBlockHash = fee.blockHash
	plan.FeeObservedBlockPosition = fee.blockPosition
	plan.MaximumFeeAtomic = exactAtomic(big.NewInt(fee.maximumFeeAtomic))
	plan.GasLimit = 0
	return plan, nil
}

func validTronNativePlan(
	plan models.EVMSweepNativePlan,
	claim nativePlanClaim,
	network TronPlanningNetwork,
) bool {
	if !sameNativePlanIdentity(plan, claim, claim.RetainAtomic) {
		return false
	}
	if plan.Outcome != models.EVMSweepNativePlanOutcomeTransfer {
		return plan.FeeMode == models.EVMSweepFeeModeNone &&
			plan.MaximumFeeAtomic.Cmp(exactAtomic(big.NewInt(0))) == 0 &&
			plan.AmountAtomic.Cmp(exactAtomic(big.NewInt(0))) == 0
	}
	if plan.FeeMode != models.EVMSweepFeeModeTronResource ||
		plan.FeeProvider != network.provider ||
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
