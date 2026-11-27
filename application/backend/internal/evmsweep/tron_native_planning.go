package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"fiatless/internal/models"
	"fiatless/internal/sweeps"

	"github.com/google/uuid"
)

var ErrNoTronPlanItem = errors.New("no eligible Tron native sweep item")

// The fee_policy a Tron plan row records.
const tronSweepFeePolicy = "normal"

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

func (network TronPlanningNetwork) pricing() sweeps.ReferenceNetwork {
	return sweeps.ReferenceNetwork{BlockchainID: network.blockchainID, Reference: network.reference}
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
			price: func(ctx context.Context, claim nativePlanClaim, now sweeps.Clock) (sweeps.Plan, error) {
				return sweeps.PriceTronNative(
					ctx, network.node, network.pricing(), nativeHolding(claim, claim.RetainAtomic), now,
				)
			},
			build: func(claim nativePlanClaim, priced sweeps.Plan) (models.EVMSweepNativePlan, error) {
				return buildTronNativePlan(claim, network, priced)
			},
		})
}

func buildTronNativePlan(
	claim nativePlanClaim,
	network TronPlanningNetwork,
	priced sweeps.Plan,
) (models.EVMSweepNativePlan, error) {
	plan := newNativePlanShell(claim, nativeOutcome(priced.Verdict), priced.Amount, claim.RetainAtomic)
	if priced.Quote == nil {
		return plan, nil
	}
	plan.FeeMode = models.EVMSweepFeeModeTronResource
	plan.FeePolicy = tronSweepFeePolicy
	plan.FeeProvider = network.provider
	plan.FeePolicyDigest = network.policyDigest
	quoteStartedAt := priced.Quote.StartedAt
	plan.FeeQuoteStartedAt = &quoteStartedAt
	plan.FeeObservedBlockHash = priced.Quote.BlockHash
	plan.FeeObservedBlockPosition = priced.Quote.BlockPosition
	plan.MaximumFeeAtomic = exactAtomic(priced.MaxFee)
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
